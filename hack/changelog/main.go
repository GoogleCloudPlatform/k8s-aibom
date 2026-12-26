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
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
	versionPattern      = regexp.MustCompile(`^v?((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))$`)
	releaseHeadingRe    = regexp.MustCompile(`^## \[((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))\] - ([0-9]{4}-[0-9]{2}-[0-9]{2})(?: \([^()]+\))?$`)
)

// The commands work on the repository's own files and run from its root.
const (
	changelogFile = "CHANGELOG.md"
	fragmentDir   = "changelog.d"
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
	// unreleased is the text between "## [Unreleased]" and rest.
	unreleased string
	// releases are the released sections, newest first.
	releases []releaseSection
}

type releaseSection struct {
	version string
	// text is the section from its heading down to the next one, with LF
	// line endings and no trailing blank lines.
	text string
}

func (s releaseSection) heading() string { return "## [" + s.version + "]" }

func (p parsedChangelog) release(version string) (releaseSection, bool) {
	for _, r := range p.releases {
		if r.version == version {
			return r, true
		}
	}
	return releaseSection{}, false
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

	switch sub {
	case "preview":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		out, err := preview(changelogFile, fragmentDir, stderr)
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
		return release(changelogFile, fragmentDir, *version, *date, stdout)

	case "verify":
		base := fs.String("base", os.Getenv("CHANGELOG_BASE_REF"), "git base ref to check CHANGELOG.md edits against")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return verify(changelogFile, fragmentDir, *base, stdout)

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
		data, err := readFile(path)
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
	firstLine = strings.TrimRight(firstLine, " \t")
	if !isValidSection(firstLine) {
		return "", "", fmt.Errorf("invalid section %q on line 1 (expected one of: %s)", firstLine, strings.Join(sectionOrder, ", "))
	}
	body := trimBlankLines(rest)
	if body == "" {
		return "", "", errors.New("fragment body is empty")
	}
	if err := checkFragmentBody(body); err != nil {
		return "", "", err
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

// parseChangelog splits CHANGELOG.md and checks its "##" headings: one
// [Unreleased] first, then dated releases in strictly descending order.
func parseChangelog(raw string) (parsedChangelog, error) {
	lines := strings.Split(raw, "\n")
	fenced, unclosed := fencedLines(lines)
	if unclosed {
		return parsedChangelog{}, errors.New("unclosed code fence")
	}
	unreleasedIdx := -1
	var headings []int
	var versions []string
	for i, level := range headingLevels(lines, fenced) {
		if level != 2 {
			continue
		}
		line := strings.TrimRight(lines[i], " \t\r")
		if unreleasedIdx == -1 {
			if line != unreleasedHeading {
				return parsedChangelog{}, fmt.Errorf("line %d: the first \"##\" heading must be %q, found %q", i+1, unreleasedHeading, line)
			}
			unreleasedIdx = i
			continue
		}
		m := releaseHeadingRe.FindStringSubmatch(line)
		if m == nil {
			return parsedChangelog{}, fmt.Errorf("line %d: invalid release heading %q (expected \"## [x.y.z] - YYYY-MM-DD\")", i+1, line)
		}
		if _, err := time.Parse(time.DateOnly, m[2]); err != nil {
			return parsedChangelog{}, fmt.Errorf("line %d: invalid date in %q", i+1, line)
		}
		if n := len(versions); n > 0 && !newerVersion(versions[n-1], m[1]) {
			return parsedChangelog{}, fmt.Errorf("line %d: version %s is duplicated or out of order", i+1, m[1])
		}
		headings = append(headings, i)
		versions = append(versions, m[1])
	}
	if unreleasedIdx == -1 {
		return parsedChangelog{}, fmt.Errorf("missing %q heading", unreleasedHeading)
	}

	end := len(lines)
	var rest string
	if len(headings) > 0 {
		end = headings[0]
		rest = strings.Join(lines[end:], "\n")
	}
	bodyLines := lines[unreleasedIdx+1 : end]

	var releases []releaseSection
	for n, start := range headings {
		stop := len(lines)
		if n+1 < len(headings) {
			stop = headings[n+1]
		}
		text := strings.TrimRight(toLF(strings.Join(lines[start:stop], "\n")), "\r\n")
		releases = append(releases, releaseSection{version: versions[n], text: text})
	}

	preamble, sections := parseSubsections(bodyLines)
	return parsedChangelog{
		beforeUnreleased: strings.Join(lines[:unreleasedIdx+1], "\n"),
		preamble:         preamble,
		sections:         sections,
		rest:             rest,
		unreleased:       strings.Join(bodyLines, "\n"),
		releases:         releases,
	}, nil
}

// newerVersion reports whether x.y.z version a is greater than b. Both come
// from releaseHeadingRe or versionPattern, so parts have no leading zeros.
func newerVersion(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range as {
		if as[i] != bs[i] {
			return len(as[i]) > len(bs[i]) || (len(as[i]) == len(bs[i]) && as[i] > bs[i])
		}
	}
	return false
}

func parseSubsections(lines []string) (string, []sectionBlock) {
	var preambleLines []string
	var sections []sectionBlock
	var currentName string
	var currentLines []string
	inSection := false
	fenced, _ := fencedLines(lines)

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

	for i, line := range lines {
		if !fenced[i] && strings.HasPrefix(line, "### ") {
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

// releasedFragments returns the fragments whose entries are already published
// verbatim in the newest released section: what an interrupted release leaves
// behind, or a fix that shipped in a patch release.
func releasedFragments(parsed parsedChangelog, frags []fragment) (released, pending []fragment) {
	for _, f := range frags {
		if len(parsed.releases) > 0 && containsAll(parsed.releases[0].text, entries(f.body)) {
			released = append(released, f)
		} else {
			pending = append(pending, f)
		}
	}
	return released, pending
}

func fragmentNames(frags []fragment) string {
	names := make([]string, len(frags))
	for i, f := range frags {
		names[i] = f.name
	}
	return strings.Join(names, ", ")
}

// readFile and writeFileAtomic go through os.Root, which confines access to
// the file's own directory.
func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(path))
}

// writeFileAtomic replaces an existing file, so that an interrupted write
// leaves either the old content or the new.
func writeFileAtomic(path string, data []byte) (err error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	info, err := root.Stat(name)
	if err != nil {
		return err
	}
	tmp := "." + name + ".tmp"
	defer func() {
		if err != nil {
			_ = root.Remove(tmp)
		}
	}()
	if err := root.WriteFile(tmp, data, info.Mode().Perm()); err != nil {
		return err
	}
	if err := root.Chmod(tmp, info.Mode().Perm()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// removeFile is replaced in tests to interrupt a release.
var removeFile = os.Remove

func removeFragments(frags []fragment, version string) error {
	var errs []error
	for _, f := range frags {
		if err := removeFile(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove fragment %s: %w", f.path, err))
		}
	}
	if len(errs) > 0 {
		errs = append(errs, fmt.Errorf("CHANGELOG.md already has section %s; fix the cause and run make changelog-release VERSION=%s again to finish", version, version))
	}
	return errors.Join(errs...)
}

func preview(changelogPath, dirPath string, warn io.Writer) (string, error) {
	frags, err := loadFragments(dirPath)
	if err != nil {
		return "", err
	}
	var parsed parsedChangelog
	data, err := readFile(changelogPath)
	if err == nil {
		parsed, err = parseChangelog(string(data))
		if err != nil {
			return "", fmt.Errorf("%s: %w", changelogPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", changelogPath, err)
	}

	released, pending := releasedFragments(parsed, frags)
	if len(released) > 0 {
		_, _ = fmt.Fprintf(warn, "changelog: left out %s, already released in %s; delete, or run make changelog-release VERSION=%s to finish an interrupted release\n",
			fragmentNames(released), parsed.releases[0].version, parsed.releases[0].version)
	}

	assembled := assembleSections(parsed, pending)
	if assembled == "" {
		return unreleasedHeading + "\n", nil
	}
	return unreleasedHeading + "\n\n" + assembled + "\n", nil
}

func release(changelogPath, dirPath, rawVersion, date string, stdout io.Writer) error {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(rawVersion))
	if m == nil {
		return fmt.Errorf("invalid VERSION %q: pass VERSION=x.y.z (for example, make changelog-release VERSION=1.8.0)", rawVersion)
	}
	version := m[1]

	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return fmt.Errorf("invalid date %q (expected YYYY-MM-DD): %w", date, err)
	}

	frags, err := loadFragments(dirPath)
	if err != nil {
		return err
	}

	data, err := readFile(changelogPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", changelogPath, err)
	}
	raw := string(data)

	parsed, err := parseChangelog(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", changelogPath, err)
	}
	released, pending := releasedFragments(parsed, frags)

	if _, ok := parsed.release(version); ok {
		// Finish a release that wrote the section but did not remove every
		// fragment.
		if parsed.releases[0].version == version && len(released) > 0 && len(pending) == 0 &&
			strings.TrimSpace(parsed.unreleased) == "" {
			if err := removeFragments(released, version); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(stdout, "changelog-release: finished %s, removed %s\n", version, fragmentNames(released))
			return nil
		}
		if len(released) > 0 && len(pending) > 0 {
			return fmt.Errorf("%s already contains a section for version %s, and %s is not in it; "+
				"restore CHANGELOG.md and changelog.d/ with git and run the release again", changelogPath, version, fragmentNames(pending))
		}
		return fmt.Errorf("%s already contains a section for version %s", changelogPath, version)
	}
	if len(parsed.releases) > 0 && !newerVersion(version, parsed.releases[0].version) {
		return fmt.Errorf("version %s is not newer than %s", version, parsed.releases[0].version)
	}
	if len(released) > 0 {
		return fmt.Errorf("%s already released in %s; delete, or run make changelog-release VERSION=%s to finish that release",
			fragmentNames(released), parsed.releases[0].version, parsed.releases[0].version)
	}

	assembled := assembleSections(parsed, pending)
	if assembled == "" {
		return errors.New("no fragments in changelog.d/ and no existing entries under [Unreleased]")
	}

	eol := "\n"
	if strings.Contains(raw, "\r\n") {
		eol = "\r\n"
	}
	head := toLF(fmt.Sprintf("%s\n\n## [%s] - %s\n\n%s\n", parsed.beforeUnreleased, version, date, assembled))
	out := strings.ReplaceAll(head, "\n", eol)
	if parsed.rest != "" {
		out += eol + parsed.rest
	}
	if _, err := parseChangelog(out); err != nil {
		return fmt.Errorf("assembled changelog is invalid, nothing written: %w", err)
	}

	if err := writeFileAtomic(changelogPath, []byte(out)); err != nil {
		return fmt.Errorf("write %s: %w", changelogPath, err)
	}
	return removeFragments(pending, version)
}

func verify(changelogPath, dirPath, baseRef string, stdout io.Writer) error {
	frags, err := loadFragments(dirPath)
	if err != nil {
		return err
	}

	data, err := readFile(changelogPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", changelogPath, err)
	}
	parsed, err := parseChangelog(string(data))
	if err != nil {
		return fmt.Errorf("%s: %w", changelogPath, err)
	}
	if released, _ := releasedFragments(parsed, frags); len(released) > 0 {
		return fmt.Errorf("%s: already released in %s; delete, or run make changelog-release VERSION=%s to finish that release",
			fragmentNames(released), parsed.releases[0].version, parsed.releases[0].version)
	}

	if baseRef != "" {
		if err := checkAgainstBase(changelogPath, dirPath, baseRef, parsed, string(data), frags); err != nil {
			return err
		}
	}

	_, _ = fmt.Fprintf(stdout, "verify-changelog: OK (%d fragment(s) valid)\n", len(frags))
	return nil
}
