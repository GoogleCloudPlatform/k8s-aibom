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

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	history = "## [1.7.0] - 2026-11-24\n\n### Fixed\n\n- **Old** (#1).\n"
	intro   = "# Changelog\n\n## [Unreleased]\n\n"
	queued  = "### Fixed\n\n- **Queued** (#2).\n  Second line.\n\n"
)

// guardRepo commits a changelog and fragments as the base and chdirs into it.
func guardRepo(t *testing.T, changelog string, fragments map[string]string) (base string) {
	t.Helper()
	repo := t.TempDir()
	t.Chdir(repo)
	runGit(t, repo, "init", "-q", ".")
	runGit(t, repo, "config", "user.name", "test")
	runGit(t, repo, "config", "user.email", "test@example.invalid")
	writeTestFile(t, "CHANGELOG.md", changelog)
	writeTestFile(t, "changelog.d/README.md", "# docs\n")
	for name, content := range fragments {
		writeTestFile(t, filepath.Join("changelog.d", name), content)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "base")
	return runGit(t, repo, "rev-parse", "HEAD")
}

func verifyRepo(base string) error {
	return verify("CHANGELOG.md", "changelog.d", base, io.Discard)
}

func wantError(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("got error %v, want one containing %q", err, substr)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var twoFragments = map[string]string{
	"3-first.md":  "Added\n\n- **First** (#3).\n",
	"4-second.md": "Fixed\n\n- **Second** (#4).\n",
}

// A new heading alone must not turn an edit into a release prep.
func TestVerify_RejectsEditsWithANewHeading(t *testing.T) {
	section := func(v, body string) string { return "## [" + v + "] - 2027-01-15\n\n" + body }
	all := "### Added\n\n- **First** (#3).\n\n### Fixed\n\n- **Queued** (#2).\n  Second line.\n\n- **Second** (#4).\n\n"
	cases := []struct {
		name      string
		changelog string
		keep      bool // keep the fragments
		wantErr   string
	}{
		{"direct edit plus heading", intro + queued + "- **Sneaky**.\n\n" + section("1.9.0", "") + history, true, "must be empty"},
		{"heading over the queued entries", intro + section("1.9.0", queued) + history, true, "was not assembled"},
		{"draft heading", intro + queued + "## [1.9.0 draft]\n\n" + history, true, "invalid release heading"},
		{"undated heading", intro + "## [1.9.0]\n\n" + all + history, false, "invalid release heading"},
		{"impossible date", intro + "## [1.9.0] - 2027-13-45\n\n" + all + history, false, "invalid date"},
		{"unbracketed heading", intro + "## 1.9.0\n\n" + all + history, false, "invalid release heading"},
		{"indented heading", intro + "  ## [1.9.0 draft]\n\n" + all + history, false, "invalid release heading"},
		{"duplicate heading", intro + section("1.9.0", all) + section("1.9.0", all) + history, false, "duplicated or out of order"},
		{"second Unreleased", intro + section("1.9.0", all) + "## [Unreleased]\n\n" + history, false, "invalid release heading"},
		{"two new releases", intro + section("1.9.0", all) + section("1.8.0", all) + history, false, "exactly one new release"},
		{"older version", intro + history + "\n" + section("1.6.0", all), false, "not newer"},
		{"released section edited", intro + section("1.9.0", all) + history + "- **Sneaky**.\n", false, "released section changed"},
		{"released section removed", intro + section("1.9.0", all), false, "was removed"},
		{"intro edited", "# Changes\n\n## [Unreleased]\n\n" + section("1.9.0", all) + history, false, "text above"},
		{"entry dropped", intro + section("1.9.0", queued) + history, false, "missing or rewrites"},
		{"entry rewritten", intro + section("1.9.0", strings.Replace(all, "Second line.", "Other line.", 1)) + history, false, "missing or rewrites"},
		{"entry extended on a new line", intro + section("1.9.0", strings.Replace(all, "Second line.\n", "Second line.\n  Appended.\n", 1)) + history, false, "missing or rewrites"},
		{"release prep", intro + section("1.9.0", all) + history, false, ""},
		{"release prep with a summary", intro + section("1.9.0", "Highlights of this release.\n\n"+all) + history, false, ""},
		{"release prep with CRLF", strings.ReplaceAll(intro+section("1.9.0", all)+history, "\n", "\r\n"), false, ""},
		{"patch note heading with trailing space", intro + "## [1.9.0] - 2027-01-15 (security PATCH)  \n\n" + all + history, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := guardRepo(t, intro+queued+history, twoFragments)
			writeTestFile(t, "CHANGELOG.md", tc.changelog)
			if !tc.keep {
				for name := range twoFragments {
					if err := os.Remove(filepath.Join("changelog.d", name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := verifyRepo(base)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantError(t, err, tc.wantErr)
		})
	}
}

func TestVerify_RejectsHeadingWithNothingToRelease(t *testing.T) {
	base := guardRepo(t, intro+history, nil)
	writeTestFile(t, "CHANGELOG.md", intro+"## [1.9.0] - 2027-01-15\n\n- **Sneaky**.\n\n"+history)
	wantError(t, verifyRepo(base), "nothing to release")
}

func TestFragments_RejectStructure(t *testing.T) {
	for name, body := range map[string]string{
		"release heading":       "- entry\n\n## [1.9.0] - 2027-01-15",
		"draft heading":         "- entry\n## [1.9.0 draft]",
		"indented release":      "- entry\n\n  ## [1.9.0] - 2027-01-15",
		"heading in list item":  "- ## [1.9.0] - 2027-01-15",
		"section heading":       "- entry\n\n### Fixed",
		"ordered list heading":  "1. ## [1.9.0] - 2027-01-15",
		"setext heading":        "[1.9.0] - 2027-01-15\n---",
		"after a closed fence":  "- entry\n\n  ```\n  x\n  ```\n## [1.9.0] - 2027-01-15",
		"fence ended by dedent": "- entry\n\n  ```\n## [1.9.0] - 2027-01-15\n  ```",
		"unclosed fence":        "- entry\n\n  ```\n  x",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parseFragmentContent("Fixed\n\n" + body + "\n"); err == nil {
				t.Fatalf("accepted %q", body)
			}
		})
	}
}

// Headings shown as examples stay valid, before and after assembly.
func TestFragments_FencedExamplesStayValid(t *testing.T) {
	example := "- **Example** (#5):\n\n  ```markdown\n  ## [Unreleased]\n  ## [9.9.9] - 2027-01-01\n  ### Fixed\n  ```\n\n" +
		"  ~~~~\n  ~~~\n  ## [9.9.8]\n  ~~~~\n\n      ## [9.9.7] indented code\n\n- ```sh\n  # a comment\n  ```"
	base := guardRepo(t, intro+history, map[string]string{"5-example.md": "Fixed \r\n\r\n" + strings.ReplaceAll(example, "\n", "\r\n") + "\r\n"})
	if err := verifyRepo(base); err != nil {
		t.Fatal(err)
	}
	shown, err := preview("CHANGELOG.md", "changelog.d", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-15", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := verifyRepo(base); err != nil {
		t.Fatal(err)
	}
	// Release writes what preview showed.
	body := strings.TrimPrefix(shown, "## [Unreleased]\n\n")
	want := intro + "## [1.8.0] - 2027-01-15\n\n" + body + "\n" + history
	if got := readTestFile(t, "CHANGELOG.md"); got != want || !strings.Contains(got, example) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRelease_RejectsOlderVersionAndKeepsCRLF(t *testing.T) {
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	guardRepo(t, crlf(intro+queued+history), nil)
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.6.9", "2027-01-15", io.Discard), "not newer")
	if err := release("CHANGELOG.md", "changelog.d", "1.10.0", "2027-01-15", io.Discard); err != nil {
		t.Fatal(err)
	}
	want := crlf(intro + "## [1.10.0] - 2027-01-15\n\n" + queued + history)
	if got := readTestFile(t, "CHANGELOG.md"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func failRemoval(t *testing.T, name string) {
	t.Helper()
	removeFile = func(path string) error {
		if filepath.Base(path) == name {
			return errors.New("injected failure")
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { removeFile = os.Remove })
}

// Removing the second of two fragments fails after CHANGELOG.md was written.
func TestRelease_RecoversFromPartialRemoval(t *testing.T) {
	base := guardRepo(t, intro+history, twoFragments)
	failRemoval(t, "4-second.md")
	err := release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-15", io.Discard)
	wantError(t, err, "VERSION=1.8.0 again")
	written := readTestFile(t, "CHANGELOG.md")

	var warn bytes.Buffer
	shown, err := preview("CHANGELOG.md", "changelog.d", &warn)
	if err != nil {
		t.Fatal(err)
	}
	if shown != "## [Unreleased]\n" || !strings.Contains(warn.String(), "4-second.md") {
		t.Fatalf("preview %q, warning %q", shown, warn.String())
	}
	wantError(t, verifyRepo(base), "already released in 1.8.0")
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.9.0", "2027-02-15", io.Discard), "VERSION=1.8.0")

	// A second failure leaves the state recoverable too.
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-16", io.Discard), "injected failure")

	removeFile = os.Remove
	if err := release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-16", io.Discard); err != nil {
		t.Fatalf("retry must finish the release: %v", err)
	}
	if got := readTestFile(t, "CHANGELOG.md"); got != written {
		t.Fatalf("retry rewrote CHANGELOG.md:\n%s", got)
	}
	if _, err := os.Stat("changelog.d/4-second.md"); !os.IsNotExist(err) {
		t.Fatalf("fragment left behind: %v", err)
	}
	if err := verifyRepo(base); err != nil {
		t.Fatal(err)
	}
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-16", io.Discard), "already contains a section")
}

func TestRelease_RetryDoesNotDropNewFragments(t *testing.T) {
	guardRepo(t, intro+history, twoFragments)
	failRemoval(t, "4-second.md")
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-15", io.Discard), "injected failure")
	removeFile = os.Remove
	writeTestFile(t, "changelog.d/6-late.md", "Fixed\n\n- **Late** (#6).\n")
	wantError(t, release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-15", io.Discard), "6-late.md is not in it")
	for _, name := range []string{"4-second.md", "6-late.md"} {
		if _, err := os.Stat(filepath.Join("changelog.d", name)); err != nil {
			t.Fatal(err)
		}
	}
}

// The v1.7.1 forward-port (commit c2967bb), cut down to the lines around the
// entries it moved.
func TestVerify_PatchForwardPort(t *testing.T) {
	before := readTestFile(t, "testdata/forward-port-1.7.1-before.md")
	after := readTestFile(t, "testdata/forward-port-1.7.1-after.md")
	tagged := readTestFile(t, "testdata/forward-port-1.7.1-tag.md")

	// The 1.6.x release branches dropped [Unreleased] when they released.
	at := strings.Index(tagged, "## [Unreleased]")
	intro171 := tagged[:at] + tagged[strings.Index(tagged, "## [1.7.1]"):]

	setup := func(t *testing.T, tag bool, tagged string) string {
		base := guardRepo(t, before, map[string]string{"423-push.md": "Fixed\n\n- **Push** (#423).\n"})
		if tag {
			main := runGit(t, ".", "rev-parse", "--abbrev-ref", "HEAD")
			runGit(t, ".", "checkout", "-q", "-b", "release-1.7")
			writeTestFile(t, "CHANGELOG.md", tagged)
			runGit(t, ".", "commit", "-q", "-am", "release 1.7.1")
			runGit(t, ".", "tag", "v1.7.1")
			runGit(t, ".", "checkout", "-q", main)
		}
		return base
	}
	replace := func(s, old, new string) string {
		if !strings.Contains(s, old) {
			t.Fatalf("testdata has no %q", old)
		}
		return strings.Replace(s, old, new, 1)
	}

	cases := []struct {
		name      string
		changelog string
		untagged  bool
		wantErr   string
		// tagChangelog replaces the CHANGELOG.md committed at the tag.
		tagChangelog string
	}{
		{name: "forward-port", changelog: after},
		{name: "tag without an Unreleased heading", changelog: after, tagChangelog: intro171},
		{name: "no tag", changelog: after, untagged: true, wantErr: "must be empty"},
		{name: "section differs from the tag", changelog: replace(after, "### Security\n\n", "### Security\n\n- **Sneaky**.\n\n"), wantErr: "differs from the one at tag"},
		{name: "new unreleased entry", changelog: replace(after, "## [Unreleased]\n", "## [Unreleased]\n\n### Added\n\n- **Sneaky**.\n"), wantErr: "cannot add or edit"},
		{name: "older section edited", changelog: after + "- **Sneaky**.\n", wantErr: "released section changed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			atTag := tagged
			if tc.tagChangelog != "" {
				atTag = tc.tagChangelog
			}
			base := setup(t, !tc.untagged, atTag)
			writeTestFile(t, "CHANGELOG.md", tc.changelog)
			// The shipped fix's fragment leaves with the entry.
			if err := os.Remove("changelog.d/423-push.md"); err != nil {
				t.Fatal(err)
			}
			err := verifyRepo(base)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantError(t, err, tc.wantErr)
		})
	}
}

// A branch behind main must not fail verify when main moved CHANGELOG.md.
func TestVerify_UsesMergeBaseWhenBranchIsBehindBase(t *testing.T) {
	base := guardRepo(t, intro+history, nil)
	mainBranch := runGit(t, ".", "rev-parse", "--abbrev-ref", "HEAD")

	// Start a feature branch at base and add a fragment without touching CHANGELOG.md.
	runGit(t, ".", "checkout", "-q", "-b", "feat/behind-main")
	writeTestFile(t, "changelog.d/10-feat.md", "Fixed\n\n- **Branch fix** (#10).\n")
	runGit(t, ".", "add", "changelog.d/10-feat.md")
	runGit(t, ".", "commit", "-q", "-m", "add fragment")

	// Advance main with a new release in CHANGELOG.md.
	runGit(t, ".", "checkout", "-q", mainBranch)
	writeTestFile(t, "CHANGELOG.md", intro+"## [1.8.0] - 2027-01-15\n\n### Fixed\n\n- **Main fix** (#9).\n\n"+history)
	runGit(t, ".", "commit", "-q", "-am", "release 1.8.0 on main")

	// Back on the behind-main feature branch, verifying against main must pass.
	runGit(t, ".", "checkout", "-q", "feat/behind-main")
	if err := verifyRepo(mainBranch); err != nil {
		t.Fatalf("behind-main branch failed against %s: %v", mainBranch, err)
	}

	// An unauthorized CHANGELOG.md edit on the feature branch must still fail.
	writeTestFile(t, "CHANGELOG.md", intro+"### Fixed\n\n- **Sneaky** (#10).\n\n"+history)
	wantError(t, verifyRepo(mainBranch), "expected exactly one new release")

	// When HEAD is an ancestor of baseRef, clean working tree passes and direct edit fails.
	runGit(t, ".", "checkout", "-q", "--", "CHANGELOG.md")
	runGit(t, ".", "checkout", "-q", base)
	if err := verifyRepo(mainBranch); err != nil {
		t.Fatalf("ancestor HEAD failed against %s: %v", mainBranch, err)
	}
	writeTestFile(t, "CHANGELOG.md", intro+"### Fixed\n\n- **Direct** (#11).\n\n"+history)
	wantError(t, verifyRepo(mainBranch), "expected exactly one new release")
	runGit(t, ".", "checkout", "-q", "--", "CHANGELOG.md")

	// Bad base refs fail cleanly without treating them as git flags.
	for _, bad := range []string{"--all", "-n1", "refs/heads/does-not-exist", "HEAD\n--all"} {
		if err := verifyRepo(bad); err == nil {
			t.Fatalf("accepted bad base ref %q", bad)
		}
	}

	// Unrelated history (as in a depth-1 shallow CI checkout) falls back to baseRef directly.
	runGit(t, ".", "checkout", "-q", "--orphan", "shallow-base")
	runGit(t, ".", "rm", "-rfq", ".")
	writeTestFile(t, "CHANGELOG.md", intro+history)
	writeTestFile(t, "changelog.d/README.md", "# docs\n")
	runGit(t, ".", "add", ".")
	runGit(t, ".", "commit", "-q", "-m", "unrelated base")
	shallowBase := runGit(t, ".", "rev-parse", "HEAD")

	runGit(t, ".", "checkout", "-q", "feat/behind-main")
	if err := verifyRepo(shallowBase); err != nil {
		t.Fatalf("unrelated identical base failed: %v", err)
	}
	writeTestFile(t, "CHANGELOG.md", intro+"### Fixed\n\n- **Sneaky** (#12).\n\n"+history)
	wantError(t, verifyRepo(shallowBase), "expected exactly one new release")
}
