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

// Command changelog previews, assembles, and verifies changelog fragments
// stored under changelog.d/.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// sectionOrder is the canonical Keep a Changelog section order used when
// assembling [Unreleased] and release sections.
var sectionOrder = []string{
	"Added",
	"Changed",
	"Deprecated",
	"Removed",
	"Fixed",
	"Security",
	"API contract",
}

var (
	fragmentNamePattern = regexp.MustCompile(`^([1-9][0-9]*)-[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.md$`)
	versionPattern      = regexp.MustCompile(`^v?([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)$`)
	releaseHeadingRe    = regexp.MustCompile(`^## \[([0-9]+\.[0-9]+\.[0-9]+[^\]]*)\]`)
)

const unreleasedHeading = "## [Unreleased]"

type fragment struct {
	name    string
	path    string
	pr      int
	section string
	body    string
}

type sectionBlock struct {
	name string
	body string
}

type parsedChangelog struct {
	// beforeUnreleased includes everything up to and including the
	// "## [Unreleased]" line (without its trailing newline).
	beforeUnreleased string
	// preamble is any non-heading text inside [Unreleased] before the first
	// "### " heading.
	preamble string
	// sections holds existing "### <Name>" blocks under [Unreleased] in order.
	sections []sectionBlock
	// rest holds everything from the first released "## [...]" heading down,
	// preserved byte-for-byte.
	rest string
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "changelog: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: changelog <preview|release|verify> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet(sub, flag.ContinueOnError)
	fs.SetOutput(stderr)

	changelogPath := fs.String("changelog", "CHANGELOG.md", "path to CHANGELOG.md")
	dirPath := fs.String("dir", "changelog.d", "path to changelog fragments directory")

	switch sub {
	case "preview":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		out, err := preview(*changelogPath, *dirPath)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, out)
		return err

	case "release":
		version := fs.String("version", "", "release version (x.y.z)")
		date := fs.String("date", time.Now().UTC().Format("2006-01-02"), "release date (YYYY-MM-DD)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return release(*changelogPath, *dirPath, *version, *date)

	case "verify":
		base := fs.String("base", os.Getenv("CHANGELOG_BASE_REF"), "git base ref to check CHANGELOG.md edits against")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return verify(*changelogPath, *dirPath, *base, stdout)

	default:
		return fmt.Errorf("unknown subcommand %q (expected preview, release, or verify)", sub)
	}
}

func isValidSection(s string) bool {
	for _, valid := range sectionOrder {
		if s == valid {
			return true
		}
	}
	return false
}

func isIgnoredEntry(name string) bool {
	return name == "README.md" || strings.HasPrefix(name, ".")
}

func loadFragments(dir string) ([]fragment, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	var frags []fragment
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if isIgnoredEntry(name) {
			continue
		}
		path := filepath.Join(dir, name)
		if entry.IsDir() {
			errs = append(errs, fmt.Errorf("%s: unexpected directory in %s", path, dir))
			continue
		}
		m := fragmentNamePattern.FindStringSubmatch(name)
		if m == nil {
			errs = append(errs, fmt.Errorf("%s: invalid filename (expected <PR number>-<short-slug>.md, lowercase alphanumeric and hyphens)", path))
			continue
		}
		prNum, err := strconv.Atoi(m[1])
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid PR number %q: %w", path, m[1], err))
			continue
		}
		data, err := os.ReadFile(path) // #nosec G304,G703 -- fragment path is enumerated from the configured changelog directory.
		if err != nil {
			errs = append(errs, fmt.Errorf("read %s: %w", path, err))
			continue
		}
		sec, body, err := parseFragmentContent(string(data))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		frags = append(frags, fragment{
			name:    name,
			path:    path,
			pr:      prNum,
			section: sec,
			body:    body,
		})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	sort.Slice(frags, func(i, j int) bool {
		if frags[i].pr != frags[j].pr {
			return frags[i].pr < frags[j].pr
		}
		return frags[i].name < frags[j].name
	})
	return frags, nil
}

func parseFragmentContent(raw string) (string, string, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(normalized) == "" {
		return "", "", errors.New("fragment is empty")
	}
	firstLine, rest, _ := strings.Cut(normalized, "\n")
	if !isValidSection(firstLine) {
		return "", "", fmt.Errorf("invalid section %q on line 1 (expected one of: %s)", firstLine, strings.Join(sectionOrder, ", "))
	}
	body := trimBlankLines(rest)
	if body == "" {
		return "", "", errors.New("fragment body is empty")
	}
	return firstLine, body, nil
}

func trimBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

func parseChangelog(raw string) (parsedChangelog, error) {
	lines := strings.Split(raw, "\n")
	unreleasedIdx := -1
	nextReleaseIdx := -1
	inFence := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if unreleasedIdx == -1 {
			if strings.TrimRight(line, "\r") == unreleasedHeading {
				unreleasedIdx = i
			}
			continue
		}
		if strings.HasPrefix(line, "## [") {
			nextReleaseIdx = i
			break
		}
	}
	if unreleasedIdx == -1 {
		return parsedChangelog{}, fmt.Errorf("missing %q heading", unreleasedHeading)
	}

	var bodyLines []string
	var rest string
	if nextReleaseIdx == -1 {
		bodyLines = lines[unreleasedIdx+1:]
	} else {
		bodyLines = lines[unreleasedIdx+1 : nextReleaseIdx]
		rest = strings.Join(lines[nextReleaseIdx:], "\n")
	}

	preamble, sections := parseSubsections(bodyLines)
	return parsedChangelog{
		beforeUnreleased: strings.Join(lines[:unreleasedIdx+1], "\n"),
		preamble:         preamble,
		sections:         sections,
		rest:             rest,
	}, nil
}

func parseSubsections(lines []string) (string, []sectionBlock) {
	var preambleLines []string
	var sections []sectionBlock
	var currentName string
	var currentLines []string
	inSection := false
	inFence := false

	flush := func() {
		if !inSection {
			return
		}
		body := trimBlankLines(strings.Join(currentLines, "\n"))
		if body != "" {
			sections = append(sections, sectionBlock{name: currentName, body: body})
		}
		currentName = ""
		currentLines = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
		}
		if !inFence && strings.HasPrefix(line, "### ") {
			flush()
			inSection = true
			currentName = strings.TrimSpace(strings.TrimPrefix(strings.TrimRight(line, "\r"), "### "))
			continue
		}
		if !inSection {
			preambleLines = append(preambleLines, line)
		} else {
			currentLines = append(currentLines, line)
		}
	}
	flush()

	return trimBlankLines(strings.Join(preambleLines, "\n")), sections
}

// assembleSections merges existing [Unreleased] subsections with fragments.
// Any custom (non-standard) subsections already under [Unreleased] are
// preserved in order, followed by standard sections in sectionOrder.
func assembleSections(existing parsedChangelog, frags []fragment) string {
	var custom []sectionBlock
	existingStd := make(map[string][]string)

	for _, blk := range existing.sections {
		if isValidSection(blk.name) {
			existingStd[blk.name] = append(existingStd[blk.name], blk.body)
		} else {
			custom = append(custom, blk)
		}
	}

	fragsBySection := make(map[string][]string)
	for _, f := range frags {
		fragsBySection[f.section] = append(fragsBySection[f.section], f.body)
	}

	var parts []string
	if existing.preamble != "" {
		parts = append(parts, existing.preamble)
	}
	for _, blk := range custom {
		parts = append(parts, fmt.Sprintf("### %s\n\n%s", blk.name, blk.body))
	}
	for _, sec := range sectionOrder {
		var entries []string
		entries = append(entries, existingStd[sec]...)
		entries = append(entries, fragsBySection[sec]...)
		if len(entries) == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("### %s\n\n%s", sec, strings.Join(entries, "\n\n")))
	}
	return strings.Join(parts, "\n\n")
}

func preview(changelogPath, dirPath string) (string, error) {
	frags, err := loadFragments(dirPath)
	if err != nil {
		return "", err
	}
	var parsed parsedChangelog
	data, err := os.ReadFile(changelogPath) // #nosec G304,G703 -- changelog path is an explicit CLI input.
	if err == nil {
		parsed, err = parseChangelog(string(data))
		if err != nil {
			return "", fmt.Errorf("%s: %w", changelogPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", changelogPath, err)
	}

	assembled := assembleSections(parsed, frags)
	if assembled == "" {
		return unreleasedHeading + "\n", nil
	}
	return unreleasedHeading + "\n\n" + assembled + "\n", nil
}

func release(changelogPath, dirPath, rawVersion, date string) error {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(rawVersion))
	if m == nil {
		return fmt.Errorf("invalid VERSION %q: pass VERSION=x.y.z (for example, make changelog-release VERSION=1.8.0)", rawVersion)
	}
	version := m[1]

	if _, err := time.Parse("2006-01-02", date); err != nil {
		return fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", date, err)
	}

	frags, err := loadFragments(dirPath)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(changelogPath) // #nosec G304,G703 -- changelog path is an explicit CLI input.
	if err != nil {
		return fmt.Errorf("read %s: %w", changelogPath, err)
	}
	raw := string(data)

	existingVersions := extractReleaseVersions(raw)
	if existingVersions[version] {
		return fmt.Errorf("%s already contains a section for version %s", changelogPath, version)
	}

	parsed, err := parseChangelog(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", changelogPath, err)
	}

	assembled := assembleSections(parsed, frags)
	if assembled == "" {
		return errors.New("no fragments in changelog.d/ and no existing entries under [Unreleased]")
	}

	var b strings.Builder
	b.WriteString(parsed.beforeUnreleased)
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "## [%s] - %s\n\n", version, date)
	b.WriteString(assembled)
	b.WriteString("\n")
	if parsed.rest != "" {
		b.WriteString("\n")
		b.WriteString(parsed.rest)
	}

	if err := os.WriteFile(changelogPath, []byte(b.String()), 0o644); err != nil { // #nosec G306 -- CHANGELOG.md is a public repository file.
		return fmt.Errorf("write %s: %w", changelogPath, err)
	}

	for _, f := range frags {
		if err := os.Remove(f.path); err != nil {
			return fmt.Errorf("remove fragment %s: %w", f.path, err)
		}
	}
	return nil
}

func extractReleaseVersions(raw string) map[string]bool {
	versions := make(map[string]bool)
	inFence := false
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := releaseHeadingRe.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil {
			versions[m[1]] = true
		}
	}
	return versions
}

func verify(changelogPath, dirPath, baseRef string, stdout io.Writer) error {
	frags, err := loadFragments(dirPath)
	if err != nil {
		return err
	}

	if baseRef != "" {
		if err := verifyChangelogUnchangedOrReleasePrep(changelogPath, baseRef); err != nil {
			return err
		}
	}

	fmt.Fprintf(stdout, "verify-changelog: OK (%d fragment(s) valid)\n", len(frags))
	return nil
}

func verifyChangelogUnchangedOrReleasePrep(changelogPath, baseRef string) error {
	current, err := os.ReadFile(changelogPath) // #nosec G304 -- changelog path is an explicit CLI input.
	if err != nil {
		return fmt.Errorf("read %s: %w", changelogPath, err)
	}

	repoRelPath := filepath.ToSlash(filepath.Clean(changelogPath))
	if filepath.IsAbs(changelogPath) {
		top, err := gitOutput("rev-parse", "--show-toplevel")
		if err != nil {
			return fmt.Errorf("resolve git repository root: %w", err)
		}
		rel, err := filepath.Rel(strings.TrimSpace(string(top)), changelogPath)
		if err != nil {
			return fmt.Errorf("resolve relative path for %s: %w", changelogPath, err)
		}
		repoRelPath = filepath.ToSlash(rel)
	}

	baseBytes, err := gitOutput("show", baseRef+":"+repoRelPath)
	if err != nil {
		return fmt.Errorf("read %s at base ref %q: %w", repoRelPath, baseRef, err)
	}

	if bytes.Equal(baseBytes, current) {
		return nil
	}

	baseVersions := extractReleaseVersions(string(baseBytes))
	currentVersions := extractReleaseVersions(string(current))
	for v := range currentVersions {
		if !baseVersions[v] {
			return nil
		}
	}

	return fmt.Errorf("%s was modified without adding a new release section; add a fragment under changelog.d/<PR>-<slug>.md instead", changelogPath)
}

func gitOutput(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...) // #nosec G204,G702 -- git arguments come from explicit verification flags.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}
