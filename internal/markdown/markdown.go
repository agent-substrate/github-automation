// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package markdown strips ignored markdown regions before scanning text
package markdown

import (
	"regexp"
	"strings"
)

var htmlCommentRE = regexp.MustCompile(`(?s)<!--.*?-->`)

// StripFencesAndComments removes fenced code blocks (matching opening fence
// character and minimum length) before removing HTML comments.
func StripFencesAndComments(body string) string {
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines))
	var fenceChar byte
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fenceLen == 0 {
			if ch, n := leadingFence(trimmed); n >= 3 {
				// backtick inline code spans contain a closing backtick on the same line
				if ch != '`' || !strings.ContainsRune(trimmed[n:], '`') {
					fenceChar = ch
					fenceLen = n
					continue
				}
			}
			out = append(out, line)
			continue
		}
		if ch, n := leadingFence(trimmed); ch == fenceChar && n >= fenceLen && n == len(trimmed) {
			fenceChar = 0
			fenceLen = 0
		}
	}
	return htmlCommentRE.ReplaceAllString(strings.Join(out, "\n"), "")
}

func leadingFence(s string) (byte, int) {
	if len(s) == 0 || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	ch := s[0]
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return ch, n
}
