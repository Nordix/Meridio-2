/*
Copyright (c) 2026 OpenInfra Foundation Europe. All rights reserved.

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

package utils

import (
	"strings"
	"testing"
)

// Real output from `kubectl get gateway` against an unreachable API server.
// The cause is the last line; everything before it is the same warning five
// times over, which is what used to dominate the failure message.
const kubectlUnreachable = `E1125 11:36:55.517972   35305 memcache.go:265] "Unhandled Error" err="couldn't get current server API group list: Get \"http://localhost:8080/api?timeout=32s\": dial tcp 127.0.0.1:8080: connect: connection refused"
E1125 11:36:55.518222   35305 memcache.go:265] "Unhandled Error" err="couldn't get current server API group list: Get \"http://localhost:8080/api?timeout=32s\": dial tcp 127.0.0.1:8080: connect: connection refused"
E1125 11:36:55.519472   35305 memcache.go:265] "Unhandled Error" err="couldn't get current server API group list: Get \"http://localhost:8080/api?timeout=32s\": dial tcp 127.0.0.1:8080: connect: connection refused"
The connection to the server localhost:8080 was refused - did you specify the right host or port?
`

func TestSummarizeOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		want   string
	}{{
		name:   "picks the cause over repeated client warnings",
		output: kubectlUnreachable,
		want:   "The connection to the server localhost:8080 was refused - did you specify the right host or port?",
	}, {
		name:   "prefers a server error over a trailing line",
		output: "some preamble\nError from server (NotFound): gateways.gateway.networking.k8s.io \"gw-x\" not found\ntrailing noise",
		want:   "Error from server (NotFound): gateways.gateway.networking.k8s.io \"gw-x\" not found",
	}, {
		name:   "falls back to the last meaningful line",
		output: "step one\nstep two\n\n",
		want:   "step two",
	}, {
		name:   "reports empty output explicitly",
		output: "\n  \n",
		want:   "(no output)",
	}, {
		name:   "picks exec failures from kubectl exec",
		output: "command terminated with exit code 1",
		want:   "command terminated with exit code 1",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SummarizeOutput(tc.output); got != tc.want {
				t.Errorf("SummarizeOutput()\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// TestSummarizeOutputTruncates guards the cap: a runaway line must not drag the
// whole output back into the error message it was meant to shrink.
func TestSummarizeOutputTruncates(t *testing.T) {
	got := SummarizeOutput("error: " + strings.Repeat("x", 5000))
	if len(got) > outputSummaryLimit+3 {
		t.Errorf("summary not truncated: %d chars", len(got))
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("truncated summary should end in an ellipsis, got %q", got[len(got)-10:])
	}
}

// TestSummarizeOutputSingleLine guards the property the error format depends
// on: a summary must never introduce newlines into a one-line error message.
func TestSummarizeOutputSingleLine(t *testing.T) {
	for _, out := range []string{kubectlUnreachable, "a\nb\nc", "", "only line"} {
		if got := SummarizeOutput(out); strings.Contains(got, "\n") {
			t.Errorf("summary contains a newline: %q", got)
		}
	}
}
