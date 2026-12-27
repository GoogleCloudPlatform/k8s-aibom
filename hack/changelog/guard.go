/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

// The base-ref guard: CHANGELOG.md may differ from the base only as the result
// of a release prep or of a patch forward-port.

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// gitObject reads one object, such as "<ref>:<path>". The name is passed on
// stdin, so it can never be taken as a git option.
func gitObject(name string) (kind string, data []byte, oidLen int, err error) {
	if strings.ContainsAny(name, "\r\n") {
		return "", nil, 0, fmt.Errorf("invalid git object name %q", name)
	}
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(name + "\n")
	out, err := cmd.Output()
	if err != nil {
		return "", nil, 0, fmt.Errorf("git cat-file %s: %w", name, err)
	}
	header, rest, _ := bytes.Cut(out, []byte("\n"))
	fields := strings.Fields(string(header))
	if len(fields) == 3 {
		if size, err := strconv.Atoi(fields[2]); err == nil && size >= 0 && size <= len(rest) {
			return fields[1], rest[:size], len(fields[0]) / 2, nil
		}
	}
	return "", nil, 0, nil // missing
}

// fragmentsAt loads the fragments committed at ref. It returns none when ref
// has no fragment directory.
func fragmentsAt(ref, dirPath string) ([]fragment, error) {
	dir := filepath.ToSlash(filepath.Clean(dirPath))
	kind, tree, oidLen, err := gitObject(ref + ":" + dir)
	if err != nil || kind != "tree" {
		return nil, err
	}
	var frags []fragment
	for len(tree) > 0 {
		// Each tree entry is "<mode> <name>\x00<binary object id>".
		head, rest, found := bytes.Cut(tree, []byte{0})
		if !found || len(rest) < oidLen {
			return nil, fmt.Errorf("unreadable tree %s:%s", ref, dir)
		}
		tree = rest[oidLen:]
		_, name, _ := strings.Cut(string(head), " ")
		if isIgnoredEntry(name) || !fragmentNamePattern.MatchString(name) {
			continue
		}
		_, data, _, err := gitObject(ref + ":" + dir + "/" + name)
		if err != nil {
			return nil, err
		}
		// A fragment that is invalid at the base cannot have been assembled;
		// the change under review is free to repair or remove it.
		if _, body, err := parseFragmentContent(string(data)); err == nil {
			frags = append(frags, fragment{name: name, body: body})
		}
	}
	return frags, nil
}

// commitOID resolves ref to its commit object ID without passing ref as a git
// command-line argument.
func commitOID(ref string) (string, error) {
	if strings.ContainsAny(ref, "\r\n") {
		return "", fmt.Errorf("invalid git ref %q", ref)
	}
	cmd := exec.Command("git", "cat-file", "--batch-check")
	cmd.Stdin = strings.NewReader(ref + "^{commit}\n")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git cat-file --batch-check %s: %w", ref, err)
	}
	fields := strings.Fields(string(bytes.TrimSpace(out)))
	if len(fields) == 3 && fields[1] == "commit" {
		return fields[0], nil
	}
	return "", fmt.Errorf("cannot resolve base ref %q", ref)
}

// resolveMergeBase returns a merge base of baseRef and HEAD, so comparing a
// local branch against origin/main ignores commits that landed on main after
// the branch diverged. In a shallow clone where HEAD and baseRef share no
// fetched history (such as a depth-1 CI checkout), it falls back to baseRef.
func resolveMergeBase(baseRef string) (string, error) {
	baseOID, err := commitOID(baseRef)
	if err != nil {
		return "", err
	}
	headOID, err := commitOID("HEAD")
	if err != nil {
		return baseOID, nil
	}
	if baseOID == headOID {
		return baseOID, nil
	}
	cmd := exec.Command("git", "rev-list", "--boundary", "--stdin")
	cmd.Stdin = strings.NewReader(headOID + "\n^" + baseOID + "\n")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-list %s..HEAD: %w", baseRef, err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		// HEAD is an ancestor of baseRef, so HEAD itself is the merge base.
		return headOID, nil
	}
	var boundaries []string
	for line := range strings.SplitSeq(trimmed, "\n") {
		if oid, ok := strings.CutPrefix(line, "-"); ok && oid != "" {
			boundaries = append(boundaries, oid)
		}
	}
	if len(boundaries) == 0 {
		// No shared ancestor in this clone (e.g., depth-1 shallow CI checkout).
		return baseOID, nil
	}
	if len(boundaries) == 1 {
		return boundaries[0], nil
	}
	topCmd := exec.Command("git", "rev-list", "--topo-order", "--max-count=1", "--stdin")
	topCmd.Stdin = strings.NewReader(strings.Join(boundaries, "\n") + "\n")
	topOut, err := topCmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-list merge-base for %s: %w", baseRef, err)
	}
	if mb := strings.TrimSpace(string(topOut)); mb != "" {
		return mb, nil
	}
	return baseOID, nil
}

func checkAgainstBase(changelogPath, dirPath, baseRef string, current parsedChangelog, raw string, remaining []fragment) error {
	baseCommit, err := resolveMergeBase(baseRef)
	if err != nil {
		return err
	}
	repoPath := filepath.ToSlash(filepath.Clean(changelogPath))
	kind, baseBytes, _, err := gitObject(baseCommit + ":" + repoPath)
	if err != nil {
		return err
	}
	if kind != "blob" {
		return fmt.Errorf("cannot read %s at base ref %q", repoPath, baseRef)
	}
	if toLF(string(baseBytes)) == toLF(raw) {
		return nil
	}
	base, err := parseChangelog(toLF(string(baseBytes)))
	if err != nil {
		return fmt.Errorf("%s at base ref %q: %w", repoPath, baseRef, err)
	}

	reject := func(format string, args ...any) error {
		return fmt.Errorf("%s was modified, but not by a release prep or a patch forward-port: %s; "+
			"for a normal change, add a fragment under changelog.d/<PR>-<slug>.md instead",
			changelogPath, fmt.Sprintf(format, args...))
	}

	if strings.TrimRight(toLF(current.beforeUnreleased), "\r") != base.beforeUnreleased {
		return reject("the text above %q changed", unreleasedHeading)
	}
	var added []releaseSection
	var kept []releaseSection
	for _, r := range current.releases {
		if _, ok := base.release(r.version); ok {
			kept = append(kept, r)
		} else {
			added = append(added, r)
		}
	}
	if len(added) != 1 {
		return reject("expected exactly one new release section, found %d", len(added))
	}
	if len(kept) != len(base.releases) {
		return reject("a released section was removed")
	}
	historyUnchanged := true
	for i, r := range kept {
		if r != base.releases[i] {
			historyUnchanged = false
		}
	}
	next := added[0]

	_, tagged, _, err := gitObject("refs/tags/v" + next.version + ":" + repoPath)
	if err != nil {
		return err
	}
	if tagged != nil {
		return checkForwardPort(base, current, next, historyUnchanged, toLF(string(tagged)), reject)
	}

	// Release prep: the new section is the newest, and everything that was
	// unreleased moved into it.
	if !historyUnchanged {
		return reject("a released section changed")
	}
	if current.releases[0].version != next.version {
		return reject("version %s has no tag and is not newer than %s", next.version, current.releases[0].version)
	}
	if strings.TrimSpace(current.unreleased) != "" {
		return reject("%q must be empty after a release prep", unreleasedHeading)
	}
	if len(remaining) > 0 {
		return reject("fragment %s was not assembled (run make changelog-release)", remaining[0].name)
	}
	pending := entries(base.unreleased)
	frags, err := fragmentsAt(baseCommit, dirPath)
	if err != nil {
		return err
	}
	for _, f := range frags {
		pending = append(pending, entries(f.body)...)
	}
	if len(pending) == 0 {
		return reject("there was nothing to release at the base ref")
	}
	for _, e := range pending {
		if !containsEntry(next.text, e) {
			return reject("section %s is missing or rewrites the unreleased entry %q", next.version, e[0])
		}
	}
	return nil
}

// checkForwardPort accepts a section copied from its release tag onto a branch
// that does not have it yet. Entries it shipped may leave [Unreleased];
// nothing may be added there.
func checkForwardPort(base, current parsedChangelog, next releaseSection, historyUnchanged bool,
	tagged string, reject func(string, ...any) error) error {
	want, tail, ok := taggedSection(tagged, next.version)
	if !ok {
		return errors.New("tag v" + next.version + " has no section for its own version")
	}
	if want != next.text {
		return reject("section %s differs from the one at tag v%s", next.version, next.version)
	}
	// Older sections may change only to match the tag exactly.
	if !historyUnchanged {
		rest := toLF(current.rest)
		at := strings.Index(rest, next.heading())
		if strings.TrimRight(rest[at:], "\n") != tail {
			return reject("a released section changed")
		}
	}
	was := entries(base.unreleased)
	for _, e := range entries(current.unreleased) {
		found := false
		for _, b := range was {
			found = found || strings.Join(b, "\n") == strings.Join(e, "\n")
		}
		if !found {
			return reject("a forward-port cannot add or edit %q entries (%q)", unreleasedHeading, e[0])
		}
	}
	return nil
}

// taggedSection returns the section for version in a tag's CHANGELOG.md, and
// everything from its heading down. A release branch need not keep an
// [Unreleased] heading, so the file is not held to parseChangelog.
func taggedSection(content, version string) (section, tail string, ok bool) {
	lines := strings.Split(content, "\n")
	fenced, _ := fencedLines(lines)
	start, end := -1, len(lines)
	for i, level := range headingLevels(lines, fenced) {
		if level != 2 {
			continue
		}
		if start >= 0 {
			end = i
			break
		}
		if m := releaseHeadingRe.FindStringSubmatch(strings.TrimRight(lines[i], " \t\r")); m != nil && m[1] == version {
			start = i
		}
	}
	if start < 0 {
		return "", "", false
	}
	return strings.TrimRight(strings.Join(lines[start:end], "\n"), "\r\n"),
		strings.TrimRight(strings.Join(lines[start:], "\n"), "\n"), true
}
