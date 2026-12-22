// Copyright 2019 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This file ports the fuzzy matcher of gopls
// (golang.org/x/tools/gopls/internal/fuzzy) so that completion keeps and
// ranks names as gopls does.

package goplz

import "bytes"

const (
	gfMaxInput   = 127
	gfMaxPattern = 63
	gfMinScore   = -10000
)

// gfScore packs a score and whether the previous character matched.
type gfScore int

func (s gfScore) val() int   { return int(s) >> 1 }
func (s gfScore) prevK() int { return int(s) & 1 }

func gfMake(val, prevK int) gfScore { return gfScore(val<<1 + prevK) }

// runeRole is the role of a byte in a name: the head of a word, the tail
// of one, or a segment separator.
type runeRole byte

const (
	rNone runeRole = iota
	rSep
	rTail
	rUCTail
	rHead
)

// gMatcher is gopls's fuzzy.Matcher. It is not safe for concurrent use.
type gMatcher struct {
	pattern       string
	patternLower  []byte
	patternShort  []byte
	caseSensitive bool
	patternRoles  []runeRole
	roles         []runeRole
	scores        [gfMaxInput + 1][gfMaxPattern + 1][2]gfScore
	scoreScale    float32
	lastLen       int
	inputBuf      [gfMaxInput]byte
	lowerBuf      [gfMaxInput]byte
	rolesBuf      [gfMaxInput]runeRole
}

func newGMatcher(pattern string) *gMatcher {
	if len(pattern) > gfMaxPattern {
		pattern = pattern[:gfMaxPattern]
	}
	m := &gMatcher{pattern: pattern, patternLower: gfLower([]byte(pattern), nil)}
	for i, c := range m.patternLower {
		if pattern[i] != c {
			m.caseSensitive = true
			break
		}
	}
	if len(pattern) > 3 {
		m.patternShort = m.patternLower[:3]
	} else {
		m.patternShort = m.patternLower
	}
	m.patternRoles = runeRoles([]byte(pattern), nil)
	if len(pattern) > 0 {
		m.scoreScale = 1 / float32(4*len(pattern))
	}
	return m
}

func (m *gMatcher) bestK(i, j int) int {
	if m.scores[i][j][0].val() < m.scores[i][j][1].val() {
		return 1
	}
	return 0
}

// Score is 0 for no match and 1 for a perfect match.
func (m *gMatcher) Score(s string) float32 {
	n := copy(m.inputBuf[:], s)
	candidate := m.inputBuf[:n]
	lower := gfLower(candidate, m.lowerBuf[:])
	m.lastLen = n
	if len(m.pattern) == 0 {
		return 1
	}
	if m.match(candidate, lower) {
		sc := m.computeScore(candidate, lower)
		if sc > gfMinScore/2 && !m.poorMatch() {
			if len(m.pattern) == len(candidate) {
				return 1
			}
			if sc < 0 {
				sc = 0
			}
			return min(float32(sc)*m.scoreScale, 1)
		}
	}
	return 0
}

func (m *gMatcher) match(candidate, candidateLower []byte) bool {
	i, j := 0, 0
	for ; i < len(candidateLower) && j < len(m.patternLower); i++ {
		if candidateLower[i] == m.patternLower[j] {
			j++
		}
	}
	if j != len(m.patternLower) {
		return false
	}
	m.roles = runeRoles(candidate, m.rolesBuf[:])
	return true
}

func (m *gMatcher) computeScore(candidate, candidateLower []byte) int {
	pattLen, candLen := len(m.pattern), len(candidate)
	for j := 0; j <= len(m.pattern); j++ {
		m.scores[0][j][0] = gfMinScore << 1
		m.scores[0][j][1] = gfMinScore << 1
	}
	m.scores[0][0][0] = gfMake(0, 0)

	segmentsLeft, lastSegStart := 1, 0
	for i := range candLen {
		if m.roles[i] == rSep {
			segmentsLeft++
			lastSegStart = i + 1
		}
	}

	consecutiveBonus := 2
	for i := 1; i <= candLen; i++ {
		role := m.roles[i-1]
		if role == rSep && segmentsLeft > 1 {
			segmentsLeft--
		}
		var skipPenalty int
		if i == 1 || (i-1) == lastSegStart {
			skipPenalty++
		}
		for j := 0; j <= pattLen; j++ {
			m.scores[i][j][1] = gfMinScore << 1
			k := 0
			if m.scores[i-1][j][0].val() < m.scores[i-1][j][1].val() {
				k = 1
			}
			skipScore := m.scores[i-1][j][k].val()
			if j != pattLen {
				skipScore -= skipPenalty
			}
			m.scores[i][j][0] = gfMake(skipScore, k)

			if j == 0 || candidateLower[i-1] != m.patternLower[j-1] {
				continue
			}
			pRole := m.patternRoles[j-1]
			if role == rTail && pRole == rHead {
				if j > 1 {
					continue
				}
				if !bytes.HasPrefix(candidateLower[i-1:], m.patternShort) {
					continue
				}
			}
			var charScore int
			if segmentsLeft <= 1 {
				charScore++
			}
			if candidate[i-1] == m.pattern[j-1] || role == rHead && !m.caseSensitive {
				charScore++
			}
			if role == rTail && pRole == rHead {
				charScore--
			}
			if j == 1 && role == rTail {
				charScore -= 4
			}
			for k := range 2 {
				sc := m.scores[i-1][j-1][k].val() + charScore
				if k == 1 || i-1 == 0 || i-1 == lastSegStart {
					sc += consecutiveBonus
				}
				if k == 0 && (role == rTail || role == rUCTail) {
					sc -= 3
				}
				if sc > m.scores[i][j][1].val() {
					m.scores[i][j][1] = gfMake(sc, k)
				}
			}
		}
	}
	return m.scores[len(candidate)][len(m.pattern)][m.bestK(len(candidate), len(m.pattern))].val()
}

// poorMatch reports two or more short matches in the middle of words.
func (m *gMatcher) poorMatch() bool {
	if len(m.pattern) < 2 {
		return false
	}
	i, j := m.lastLen, len(m.pattern)
	k := m.bestK(i, j)
	var counter, run int
	for i > 0 {
		take := k == 1
		k = m.scores[i][j][k].prevK()
		if take {
			run++
			if k == 0 && run < 3 && m.roles[i-1] == rTail {
				counter++
				if counter > 1 {
					return true
				}
			}
			j--
		} else {
			run = 0
		}
		i--
	}
	return false
}

// gfTypes classifies ASCII bytes: 0 none, 1 punctuation, 2 lower case or
// digit, 3 upper case.
const gfTypes = "00000000000000000000000000000000000000000000001122222222221000000333333333333333333333333330000002222222222222222222222222200000"

func runeRoles(candidate []byte, reuse []runeRole) []runeRole {
	const (
		rtNone = iota
		rtPunct
		rtLower
		rtUpper
	)
	var output []runeRole
	if cap(reuse) < len(candidate) {
		output = make([]runeRole, 0, len(candidate))
	} else {
		output = reuse[:0]
	}
	prev, prev2 := rtNone, rtNone
	for i := range candidate {
		role := rNone
		curr := rtLower
		if candidate[i] < 0x80 {
			curr = int(gfTypes[candidate[i]] - '0')
		}
		switch curr {
		case rtLower:
			if prev == rtNone || prev == rtPunct {
				role = rHead
			} else {
				role = rTail
			}
		case rtUpper:
			role = rHead
			if prev == rtUpper && i+1 == len(candidate) {
				role = rUCTail
			}
		case rtPunct:
			if candidate[i] == '.' || candidate[i] == ':' {
				role = rSep
			}
		}
		if curr != rtLower {
			if i > 1 && output[i-1] == rHead && prev2 == rtUpper && (output[i-2] == rHead || output[i-2] == rUCTail) {
				output[i-1] = rUCTail
			}
		}
		output = append(output, role)
		prev2 = prev
		prev = curr
	}
	return output
}

// gfLower lower-cases the ASCII letters of input.
func gfLower(input, reuse []byte) []byte {
	output := reuse
	if cap(reuse) < len(input) {
		output = make([]byte, len(input))
	}
	output = output[:len(input)]
	for i, c := range input {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		output[i] = c
	}
	return output
}
