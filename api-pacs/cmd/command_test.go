package main

import (
	"bytes"
	"strings"
	"testing"
)

// The harm: a command with a wrong number of arguments fell through to a
// second server, which interrupts a running model deployment.
func TestACommandWithWrongArgumentsNeverStartsTheServer(t *testing.T) {
	ran := []string{}
	fakes := map[string]command{}
	for name, real := range commands {
		real.run = func([]string) int { ran = append(ran, name); return 0 }
		fakes[name] = real
	}
	for _, line := range []string{
		"medlog-verify", "medlog-set-aside", "medlog-requeue t", "medlog-requeue t e x",
		"medlog-acknowledge t e", "medlog-acknowledge t e an unquoted reason",
		"medlog-backfill-feedback", "medlog-annotate-triggers", "medlog-typo t", "log-hash",
		"medlog_verify t", "loghash 1.2", "backfill-orthanc --dry-run", "--help", "serve",
		"backfill-orthanc-tenant-studies --dryrun", "backfill-orthanc-tenant-studies -n",
	} {
		var stderr bytes.Buffer
		if code, isCommand := runCommand(strings.Fields(line), fakes, &stderr); !isCommand || code != 64 || stderr.Len() == 0 {
			t.Errorf("%q: code %d, command %v, %q", line, code, isCommand, stderr.String())
		}
	}
	if len(ran) != 0 {
		t.Fatalf("ran %v", ran)
	}
	for _, args := range [][]string{
		{"log-hash", "1.2"}, {"backfill-orthanc-tenant-studies"}, {"backfill-orthanc-tenant-studies", "--dry-run"},
		{"medlog-verify", "t"}, {"medlog-acknowledge", "t", "e", "a quoted reason"},
	} {
		if code, isCommand := runCommand(args, fakes, &bytes.Buffer{}); !isCommand || code != 0 || ran[len(ran)-1] != args[0] {
			t.Errorf("%v did not run", args)
		}
	}
	if _, isCommand := runCommand(nil, fakes, &bytes.Buffer{}); isCommand {
		t.Error("no argument starts the server")
	}
}
