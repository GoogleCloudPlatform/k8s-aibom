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

// The small part of Markdown block structure that the changelog tooling needs:
// which lines are inside fenced code, which are headings, and where one entry
// ends and the next begins.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	fenceOpenRe  = regexp.MustCompile("^([ \t]*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?)(`{3,}[^`]*|~{3,}.*)$")
	atxHeadingRe = regexp.MustCompile(`^ {0,3}(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?(#{1,6})(?:[ \t]|$)`)
	setextRe     = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
)

func toLF(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " \t")) }

// fencedLines reports, for each line, whether it is part of a fenced code
// block (delimiters included). unclosed is true when a fence is still open at
// the end.
func fencedLines(lines []string) (fenced []bool, unclosed bool) {
	fenced = make([]bool, len(lines))
	var marker string // the opening run of backticks or tildes, "" outside a fence
	var indent int
	for i, raw := range lines {
		line := strings.TrimRight(raw, " \t\r")
		if marker != "" {
			// A less indented line ends the list item holding the fence,
			// and the fence with it.
			if line == "" || indentOf(line) >= indent {
				fenced[i] = true
				t := strings.TrimLeft(line, " \t")
				if strings.HasPrefix(t, marker) && strings.Trim(t, marker[:1]) == "" && indentOf(line) < indent+4 {
					marker = ""
				}
				continue
			}
			marker = ""
		}
		if m := fenceOpenRe.FindStringSubmatch(line); m != nil {
			fenced[i] = true
			indent = len(m[1])
			marker = m[2][:len(m[2])-len(strings.TrimLeft(m[2], m[2][:1]))]
		}
	}
	return fenced, marker != ""
}

// headingLevels returns the heading level of each line, or 0. Lines in fenced
// or indented code are never headings. An underlined (setext) heading is
// reported on the line above the underline.
func headingLevels(lines []string, fenced []bool) []int {
	levels := make([]int, len(lines))
	for i, raw := range lines {
		if fenced[i] {
			continue
		}
		line := strings.TrimRight(raw, "\r")
		if m := atxHeadingRe.FindStringSubmatch(line); m != nil {
			levels[i] = len(m[1])
			continue
		}
		m := setextRe.FindStringSubmatch(line)
		if m == nil || i == 0 || fenced[i-1] || levels[i-1] != 0 {
			continue
		}
		above := strings.TrimSpace(lines[i-1])
		if above == "" || strings.HasPrefix(above, "- ") || indentOf(lines[i-1]) >= 4 {
			continue // a thematic break, not a heading
		}
		if m[1][0] == '=' {
			levels[i-1] = 1
		} else {
			levels[i-1] = 2
		}
	}
	return levels
}

// checkFragmentBody rejects a body that would change the structure of
// CHANGELOG.md once assembled into it.
func checkFragmentBody(body string) error {
	lines := strings.Split(body, "\n")
	fenced, unclosed := fencedLines(lines)
	if unclosed {
		return errors.New("unclosed code fence")
	}
	for i, level := range headingLevels(lines, fenced) {
		if level >= 1 && level <= 3 {
			return fmt.Errorf("heading %q is not allowed in a fragment (use a fenced code block for examples)", strings.TrimSpace(lines[i]))
		}
	}
	return nil
}

// entries splits changelog text into its entries: each top-level bullet or
// paragraph with its continuation lines. "###" headings and blank lines are
// dropped, so entries can be compared after they are regrouped.
func entries(text string) [][]string {
	lines := strings.Split(toLF(text), "\n")
	fenced, _ := fencedLines(lines)
	levels := headingLevels(lines, fenced)
	var out [][]string
	var cur []string
	blank := true
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
		}
		cur = nil
	}
	for i, raw := range lines {
		line := strings.TrimRight(raw, " \t\r")
		switch {
		case line == "":
			blank = true
			continue
		case levels[i] > 0 && levels[i] <= 3:
			flush()
			blank = true
			continue
		case !fenced[i] && indentOf(line) == 0 && (blank || strings.HasPrefix(line, "- ")):
			flush()
		}
		cur = append(cur, line)
		blank = false
	}
	flush()
	return out
}

// containsEntry reports whether entry appears whole in text: the same lines,
// not followed by further continuation lines.
func containsEntry(text string, entry []string) bool {
	var lines []string
	for _, l := range strings.Split(toLF(text), "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			lines = append(lines, l)
		}
	}
	for i := 0; i+len(entry) <= len(lines); i++ {
		end := i + len(entry)
		if strings.Join(lines[i:end], "\n") == strings.Join(entry, "\n") &&
			(end == len(lines) || indentOf(lines[end]) == 0) {
			return true
		}
	}
	return false
}

func containsAll(text string, list [][]string) bool {
	for _, e := range list {
		if !containsEntry(text, e) {
			return false
		}
	}
	return true
}
