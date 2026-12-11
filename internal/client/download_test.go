// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"testing"

	"go.xyrillian.de/gg/assert"
)

func TestReferrersLinkRx(t *testing.T) {
	cases := []struct {
		input    string
		expected [][]string
	}{
		{
			input: `<?page=2>; rel="next"; extension`,
			expected: [][]string{
				{`<?page=2>; rel="next"; extension`, `?page=2`, `; rel="next"; extension`},
			},
		},
		{
			input: `<?page=1>; rel=prev, <?page=2>; rel="next"`,
			expected: [][]string{
				{`<?page=1>; rel=prev`, `?page=1`, `; rel=prev`},
				{`, <?page=2>; rel="next"`, `?page=2`, `; rel="next"`},
			},
		},
		{
			input: `<https://registry.example.org/referrers?values=a,b>; title="a \"quote, still title"; rel="next"`,
			expected: [][]string{
				{`<https://registry.example.org/referrers?values=a,b>; title="a \"quote, still title"; rel="next"`, `https://registry.example.org/referrers?values=a,b`, `; title="a \"quote, still title"; rel="next"`},
			},
		},
		{
			input:    "",
			expected: nil,
		},
	}

	for _, tc := range cases {
		t.Run("input="+tc.input, func(t *testing.T) {
			submatches := referrersLinkRx.FindAllStringSubmatch(tc.input, -1)
			assert.Equal(t, submatches, tc.expected)
		})
	}
}

func TestReferrersLinkParamRx(t *testing.T) {
	cases := []struct {
		input    string
		expected [][]string
	}{
		{
			input: `; rel="next"; extension`,
			expected: [][]string{
				{`; rel="next"`, "rel", `"next"`},
				{`; extension`, "extension", ""},
			},
		},
		{
			input: `; extension; rel = next`,
			expected: [][]string{
				{`; extension`, "extension", ""},
				{`; rel = next`, "rel", "next"},
			},
		},
		{
			input: `; rel="prev next"`,
			expected: [][]string{
				{`; rel="prev next"`, "rel", `"prev next"`},
			},
		},
		{
			input: `; title="a \"quote; rel=prev, still title"; rel="next"`,
			expected: [][]string{
				{`; title="a \"quote; rel=prev, still title"`, "title", `"a \"quote; rel=prev, still title"`},
				{`; rel="next"`, "rel", `"next"`},
			},
		},
		{
			input:    "",
			expected: nil,
		},
	}

	for _, tc := range cases {
		t.Run("input="+tc.input, func(t *testing.T) {
			submatches := referrersLinkParamRx.FindAllStringSubmatch(tc.input, -1)
			assert.Equal(t, submatches, tc.expected)
		})
	}
}
