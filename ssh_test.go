package main

import "testing"

func TestRemoteHost(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args []string
		want string
	}{
		{"ssh", []string{"dev@box.ts.net", "id"}, "box.ts.net"},
		{"ssh", []string{"box"}, "box"},
		{"scp", []string{"-r", "./a:b", "dev@box.ts.net:/tmp/"}, "box.ts.net"},
		{"scp", []string{"box:/etc/hosts", "."}, "box"},
		{"scp", []string{"a", "b"}, ""},
	} {
		if got := remoteHost(tc.tool, tc.args); got != tc.want {
			t.Errorf("%s %v = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
}
