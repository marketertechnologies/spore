package main

import (
	"flag"
	"reflect"
	"testing"
)

func TestParseInterspersed(t *testing.T) {
	for _, args := range [][]string{
		{"allow-domain", "x.example.com", "--reason", "need it"},
		{"--reason", "need it", "allow-domain", "x.example.com"},
		{"allow-domain", "--reason", "need it", "x.example.com"},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		reason := fs.String("reason", "", "")
		pos, err := parseInterspersed(fs, args)
		if err != nil || *reason != "need it" || !reflect.DeepEqual(pos, []string{"allow-domain", "x.example.com"}) {
			t.Errorf("%q: pos=%q reason=%q err=%v", args, pos, *reason, err)
		}
	}
}

func TestSandboxRequestUsageAndNoBroker(t *testing.T) {
	t.Setenv("SPORE_SECRETS_SOCKET", t.TempDir()+"/none.sock")
	for name, tc := range map[string]struct {
		run  func([]string) int
		args []string
		want int
	}{
		"request without reason":         {runSandboxRequest, []string{"allow-domain", "x.example.com"}, 2},
		"request without value":          {runSandboxRequest, []string{"allow-domain", "--reason", "r"}, 2},
		"disable-sandbox with a value":   {runSandboxRequest, []string{"disable-sandbox", "x", "--reason", "r"}, 2},
		"request with no broker":         {runSandboxRequest, []string{"allow-domain", "x.example.com", "--reason", "r"}, 1},
		"disable-sandbox with no broker": {runSandboxRequest, []string{"disable-sandbox", "--reason", "r"}, 1},
		"approve without id":             {runSandboxApprove, nil, 2},
		"approve with no broker":         {runSandboxApprove, []string{"sr-1", "--for", "7d"}, 1},
		"deny without id":                {runSandboxDeny, nil, 2},
		"deny with no broker":            {runSandboxDeny, []string{"sr-1", "--reason", "no"}, 1},
		"requests with no broker":        {runSandboxRequests, nil, 1},
		"requests with a stray argument": {runSandboxRequests, []string{"x"}, 2},
	} {
		if got := tc.run(tc.args); got != tc.want {
			t.Errorf("%s: exit %d, want %d", name, got, tc.want)
		}
	}
}
