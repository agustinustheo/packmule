package main

import (
	"slices"
	"testing"
)

func TestShellCommandArgs(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, nil},
		{[]string{}, []string{}},
		{[]string{"--"}, []string{}},
		{[]string{"ls", "-la"}, []string{"ls", "-la"}},
		{[]string{"--", "ls", "-la"}, []string{"ls", "-la"}},
		{[]string{"--", "grep", "--", "-v", "foo"}, []string{"grep", "--", "-v", "foo"}},
	}
	for _, tc := range cases {
		if got := shellCommandArgs(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("shellCommandArgs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
