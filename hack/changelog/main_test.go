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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPreview_OrderAndNumericSort(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "CHANGELOG.md")
	fragDir := filepath.Join(dir, "changelog.d")

	writeTestFile(t, changelog, "# Changelog\n\n## [Unreleased]\n\n## [1.7.0] - 2026-11-24\n\n### Added\n\n- old\n")
	writeTestFile(t, filepath.Join(fragDir, "README.md"), "# ignored\n")
	writeTestFile(t, filepath.Join(fragDir, ".gitkeep"), "")

	// Deliberately out of section order and out of numeric PR order (9 vs 10 vs 100).
	writeTestFile(t, filepath.Join(fragDir, "100-api.md"), "API contract\n\n- **API change** (#100).\n")
	writeTestFile(t, filepath.Join(fragDir, "10-fix-ten.md"), "Fixed\n- **Fix ten** (#10).\n")
	writeTestFile(t, filepath.Join(fragDir, "9-fix-nine.md"), "Fixed\r\n\r\n- **Fix nine** (#9).\r\n")
	writeTestFile(t, filepath.Join(fragDir, "50-sec.md"), "Security\n\n- **Sec fix** (#50).\n")
	writeTestFile(t, filepath.Join(fragDir, "40-rem.md"), "Removed\n\n- **Removed** (#40).\n")
	writeTestFile(t, filepath.Join(fragDir, "30-dep.md"), "Deprecated\n\n- **Deprecated** (#30).\n")
	writeTestFile(t, filepath.Join(fragDir, "20-chg.md"), "Changed\n\n- **Changed** (#20).\n")
	writeTestFile(t, filepath.Join(fragDir, "10-add-b.md"), "Added\n\n- **Add B** (#10).\n")
	writeTestFile(t, filepath.Join(fragDir, "10-add-a.md"), "Added\n\n- **Add A** (#10).\n")

	var stdout, stderr bytes.Buffer
	t.Chdir(dir)
	err := run([]string{"preview"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("preview failed: %v (stderr: %s)", err, stderr.String())
	}

	want := strings.Join([]string{
		"## [Unreleased]",
		"",
		"### Added",
		"",
		"- **Add A** (#10).",
		"",
		"- **Add B** (#10).",
		"",
		"### Changed",
		"",
		"- **Changed** (#20).",
		"",
		"### Deprecated",
		"",
		"- **Deprecated** (#30).",
		"",
		"### Removed",
		"",
		"- **Removed** (#40).",
		"",
		"### Fixed",
		"",
		"- **Fix nine** (#9).",
		"",
		"- **Fix ten** (#10).",
		"",
		"### Security",
		"",
		"- **Sec fix** (#50).",
		"",
		"### API contract",
		"",
		"- **API change** (#100).",
		"",
	}, "\n")

	if stdout.String() != want {
		t.Fatalf("preview mismatch:\n--- got ---\n%s\n--- want ---\n%s", stdout.String(), want)
	}
}

func TestPreview_MergesExistingUnreleasedAndCustomSection(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "CHANGELOG.md")
	fragDir := filepath.Join(dir, "changelog.d")

	fence := strings.Repeat("\x60", 3)
	existing := strings.Join([]string{
		"# Changelog",
		"",
		"## [Unreleased]",
		"",
		"### Custom highlight (v1.8.0)",
		"",
		"- **Existing highlight** with code fence:",
		"",
		"  " + fence + "diff",
		"  ### not a heading",
		"  ## [9.9.9] - not a release",
		"  " + fence,
		"",
		"### Fixed",
		"",
		"- **Existing fix** (#400).",
		"",
		"## [1.7.1] - 2026-12-14",
		"",
		"### Security",
		"",
		"- **Released item**.",
		"",
	}, "\n")
	writeTestFile(t, changelog, existing)
	writeTestFile(t, filepath.Join(fragDir, "481-new-fix.md"), "Fixed\n\n- **Fragment fix** (#481).\n")
	writeTestFile(t, filepath.Join(fragDir, "482-new-feat.md"), "Added\n\n- **Fragment feat** (#482).\n")

	out, err := preview(changelog, fragDir, io.Discard)
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}

	idxCustom := strings.Index(out, "### Custom highlight (v1.8.0)")
	idxAdded := strings.Index(out, "### Added")
	idxFixed := strings.Index(out, "### Fixed")
	idxExistingFix := strings.Index(out, "**Existing fix**")
	idxFragFix := strings.Index(out, "**Fragment fix**")

	if idxCustom < 0 || idxAdded < 0 || idxFixed < 0 || idxExistingFix < 0 || idxFragFix < 0 {
		t.Fatalf("missing expected content in preview:\n%s", out)
	}
	if idxCustom >= idxAdded || idxAdded >= idxFixed || idxFixed >= idxExistingFix || idxExistingFix >= idxFragFix {
		t.Fatalf("unexpected ordering in preview:\n%s", out)
	}
	if strings.Contains(out, "Released item") {
		t.Fatalf("preview must not include released sections:\n%s", out)
	}
}

func TestPreview_Empty(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "CHANGELOG.md")
	fragDir := filepath.Join(dir, "changelog.d")

	writeTestFile(t, changelog, "# Changelog\n\n## [Unreleased]\n\n## [1.7.0] - 2026-11-24\n\n### Fixed\n\n- old\n")
	writeTestFile(t, filepath.Join(fragDir, "README.md"), "# docs\n")

	out, err := preview(changelog, fragDir, io.Discard)
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if out != "## [Unreleased]\n" {
		t.Fatalf("got %q, want %q", out, "## [Unreleased]\n")
	}
}

func TestRelease_WritesChangelogDeletesFragmentsPreservesReleased(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "CHANGELOG.md")
	fragDir := filepath.Join(dir, "changelog.d")

	releasedSpan := "## [1.7.1] - 2026-12-14\n\n### Security\n\n- **Patch** (#462).\n"
	initial := "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- **Pre-switch fix** (#479).\n\n" + releasedSpan
	writeTestFile(t, changelog, initial)
	writeTestFile(t, filepath.Join(fragDir, "README.md"), "# keep me\n")
	writeTestFile(t, filepath.Join(fragDir, ".gitkeep"), "")
	writeTestFile(t, filepath.Join(fragDir, "490-second.md"), "Fixed\n\n- **Second fix** (#490).\n")
	writeTestFile(t, filepath.Join(fragDir, "485-first.md"), "Added\n\n- **First feature** (#485).\n")

	var stdout, stderr bytes.Buffer
	t.Chdir(dir)
	err := run([]string{"release", "-version", "v1.8.0", "-date", "2027-01-15"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("release failed: %v", err)
	}

	gotBytes, err := os.ReadFile(changelog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)

	want := strings.Join([]string{
		"# Changelog",
		"",
		"## [Unreleased]",
		"",
		"## [1.8.0] - 2027-01-15",
		"",
		"### Added",
		"",
		"- **First feature** (#485).",
		"",
		"### Fixed",
		"",
		"- **Pre-switch fix** (#479).",
		"",
		"- **Second fix** (#490).",
		"",
	}, "\n") + "\n" + releasedSpan

	if got != want {
		t.Fatalf("CHANGELOG.md mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}

	if _, err := os.Stat(filepath.Join(fragDir, "485-first.md")); !os.IsNotExist(err) {
		t.Fatalf("expected 485-first.md to be removed")
	}
	if _, err := os.Stat(filepath.Join(fragDir, "490-second.md")); !os.IsNotExist(err) {
		t.Fatalf("expected 490-second.md to be removed")
	}
	if _, err := os.Stat(filepath.Join(fragDir, "README.md")); err != nil {
		t.Fatalf("expected README.md to stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fragDir, ".gitkeep")); err != nil {
		t.Fatalf("expected .gitkeep to stay: %v", err)
	}
}

func TestRelease_ValidationErrors(t *testing.T) {
	dir := t.TempDir()
	changelog := filepath.Join(dir, "CHANGELOG.md")
	fragDir := filepath.Join(dir, "changelog.d")

	writeTestFile(t, changelog, "# Changelog\n\n## [Unreleased]\n\n## [1.7.1] - 2026-12-14\n\n### Fixed\n\n- old\n")
	writeTestFile(t, filepath.Join(fragDir, "README.md"), "# docs\n")

	for _, badVer := range []string{"", "dev", "1.8", "v1.8"} {
		if err := release(changelog, fragDir, badVer, "2027-01-15", io.Discard); err == nil {
			t.Fatalf("expected error for version %q", badVer)
		}
	}
	if err := release(changelog, fragDir, "1.8.0", "not-a-date", io.Discard); err == nil {
		t.Fatal("expected error for invalid date")
	}
	if err := release(changelog, fragDir, "1.7.1", "2027-01-15", io.Discard); err == nil {
		t.Fatal("expected error for duplicate version")
	}
	if err := release(changelog, fragDir, "1.8.0", "2027-01-15", io.Discard); err == nil {
		t.Fatal("expected error when there is nothing to release")
	}

	before, _ := os.ReadFile(changelog)
	writeTestFile(t, filepath.Join(fragDir, "500-bad.md"), "NotASection\n\n- bad\n")
	if err := release(changelog, fragDir, "1.8.0", "2027-01-15", io.Discard); err == nil {
		t.Fatal("expected error for invalid fragment")
	}
	after, _ := os.ReadFile(changelog)
	if !bytes.Equal(before, after) {
		t.Fatal("CHANGELOG.md was modified despite invalid fragment")
	}
}

func TestVerify_FragmentValidation(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
		isDir   bool
		wantErr string
	}{
		{
			name:    "valid fragment",
			file:    "440-changelog-fragments.md",
			content: "Added\n\n- **Fragments** (#440).\n",
		},
		{
			name:    "valid single char slug",
			file:    "1-a.md",
			content: "API contract\n- **Contract** (#1).\n",
		},
		{
			name:    "bad filename no pr number",
			file:    "fix-bug.md",
			content: "Fixed\n\n- bug\n",
			wantErr: "invalid filename",
		},
		{
			name:    "bad filename leading zero",
			file:    "042-fix.md",
			content: "Fixed\n\n- bug\n",
			wantErr: "invalid filename",
		},
		{
			name:    "bad filename uppercase",
			file:    "440-Fix.md",
			content: "Fixed\n\n- bug\n",
			wantErr: "invalid filename",
		},
		{
			name:    "bad filename non-md",
			file:    "440-fix.txt",
			content: "Fixed\n\n- bug\n",
			wantErr: "invalid filename",
		},
		{
			name:    "unexpected directory",
			file:    "subdir",
			isDir:   true,
			wantErr: "unexpected directory",
		},
		{
			name:    "invalid section heading with hashes",
			file:    "440-fix.md",
			content: "### Fixed\n\n- bug\n",
			wantErr: "invalid section",
		},
		{
			name:    "unknown section",
			file:    "440-fix.md",
			content: "Bugfix\n\n- bug\n",
			wantErr: "invalid section",
		},
		{
			name:    "empty file",
			file:    "440-empty.md",
			content: "   \n",
			wantErr: "fragment is empty",
		},
		{
			name:    "empty body",
			file:    "440-nobody.md",
			content: "Fixed\n\n   \n",
			wantErr: "fragment body is empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fragDir := filepath.Join(dir, "changelog.d")
			writeTestFile(t, filepath.Join(fragDir, "README.md"), "# readme\n")
			target := filepath.Join(fragDir, tc.file)
			if tc.isDir {
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, target, tc.content)
			}

			writeTestFile(t, filepath.Join(dir, "CHANGELOG.md"), "# Changelog\n\n## [Unreleased]\n")

			var out bytes.Buffer
			err := verify(filepath.Join(dir, "CHANGELOG.md"), fragDir, "", &out)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestVerify_GitBaseGuard(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", ".")
	runGit(t, repo, "config", "user.name", "test")
	runGit(t, repo, "config", "user.email", "test@example.invalid")

	changelog := filepath.Join(repo, "CHANGELOG.md")
	fragDir := filepath.Join(repo, "changelog.d")
	baseChangelog := "# Changelog\n\n## [Unreleased]\n\n## [1.7.1] - 2026-12-14\n\n### Fixed\n\n- one\n"
	writeTestFile(t, changelog, baseChangelog)
	writeTestFile(t, filepath.Join(fragDir, "README.md"), "# docs\n")
	writeTestFile(t, filepath.Join(fragDir, "480-queued.md"), "Fixed\n\n- **Queued** (#480).\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "base")
	baseSHA := runGit(t, repo, "rev-parse", "HEAD")

	t.Chdir(repo)

	// 1. Normal PR adding only a fragment passes.
	writeTestFile(t, filepath.Join(fragDir, "481-fix.md"), "Fixed\n\n- **Fix** (#481).\n")
	var out bytes.Buffer
	if err := verify("CHANGELOG.md", "changelog.d", baseSHA, &out); err != nil {
		t.Fatalf("normal PR with fragment should pass: %v", err)
	}

	// 2. Normal PR editing CHANGELOG.md under [Unreleased] fails.
	writeTestFile(t, changelog, "# Changelog\n\n## [Unreleased]\n\n### Fixed\n\n- **Sneaky edit**.\n\n## [1.7.1] - 2026-12-14\n\n### Fixed\n\n- one\n")
	if err := verify("CHANGELOG.md", "changelog.d", baseSHA, &out); err == nil {
		t.Fatal("PR editing CHANGELOG.md without a new release heading must fail")
	}

	// 3. Re-adding an already existing version heading must still fail.
	writeTestFile(t, changelog, "# Changelog\n\n## [Unreleased]\n\n## [1.7.1] - 2026-12-14\n\n### Fixed\n\n- extra\n- one\n")
	if err := verify("CHANGELOG.md", "changelog.d", baseSHA, &out); err == nil {
		t.Fatal("PR modifying existing release section without a new release heading must fail")
	}

	// 4. Release-prep PR produced by release() passes.
	writeTestFile(t, changelog, baseChangelog)
	if err := release("CHANGELOG.md", "changelog.d", "1.8.0", "2027-01-15", io.Discard); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	if err := verify("CHANGELOG.md", "changelog.d", baseSHA, &out); err != nil {
		t.Fatalf("release-prep PR should pass: %v", err)
	}

	// 5. Invalid base ref fails cleanly.
	if err := verify("CHANGELOG.md", "changelog.d", "nonexistent-ref-12345", &out); err == nil {
		t.Fatal("unknown base ref must fail")
	}
}
