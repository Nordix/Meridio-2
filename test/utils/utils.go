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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	. "github.com/onsi/ginkgo/v2" // nolint:revive,staticcheck
)

const (
	certmanagerVersion = "v1.19.2"
	certmanagerURLTmpl = "https://github.com/cert-manager/cert-manager/releases/download/%s/cert-manager.yaml"

	defaultKindBinary  = "kind"
	defaultKindCluster = "kind"
)

func warnError(err error) {
	_, _ = fmt.Fprintf(GinkgoWriter, "warning: %v\n", err)
}

// TraceEnvVar, when set to a non-empty value, makes Run log every command it
// executes to the Ginkgo writer.
//
// It is off by default because almost every assertion in the e2e suites polls
// through Run inside an Eventually. At the suite's 2 second polling interval a
// single slow convergence emits dozens of identical "running: kubectl get ..."
// lines, which is what used to bury the actual failure in the report.
const TraceEnvVar = "E2E_TRACE"

// outputSummaryLimit caps the command output embedded in a returned error.
const outputSummaryLimit = 300

// noisyOutputPatterns are lines kubectl emits that never explain a failure.
// They are skipped when picking the salient line for an error message; a
// failed `kubectl get` against an unreachable API server repeats the memcache
// warning five times before printing the one line that matters.
var noisyOutputPatterns = []string{
	"memcache.go",
	"Unhandled Error",
}

// salientOutputPrefixes are the line openings that carry the actual cause,
// preferred over merely being the last line of output.
var salientOutputPrefixes = []string{
	"Error from server",
	"error:",
	"Error:",
	"The connection to the server",
	"command terminated with exit code",
	"fatal",
}

// SummarizeOutput reduces command output to the single most informative line,
// for embedding in an error message. The full output is logged separately.
func SummarizeOutput(output string) string {
	var lines []string
	for l := range strings.SplitSeq(output, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		noisy := false
		for _, p := range noisyOutputPatterns {
			if strings.Contains(l, p) {
				noisy = true
				break
			}
		}
		if !noisy {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return "(no output)"
	}

	pick := lines[len(lines)-1]
	for _, l := range lines {
		for _, p := range salientOutputPrefixes {
			if strings.HasPrefix(l, p) {
				pick = l
				break
			}
		}
		if pick == l {
			break
		}
	}
	if len(pick) > outputSummaryLimit {
		pick = pick[:outputSummaryLimit] + "..."
	}
	return pick
}

// commandError is the error Run returns when a command fails.
//
// It implements Gomega's GomegaStringer so that Expect(err).NotTo(HaveOccurred())
// prints just the message. Gomega's default error formatting adds a type
// banner and a struct dump of the fields, which repeated the whole message a
// second time.
type commandError struct {
	command string
	status  string
	summary string
}

func (e *commandError) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.command, e.status, e.summary)
}

// GomegaString returns an empty representation on purpose.
//
// Gomega's format.Object already prints err.Error() for any error, and then
// appends a representation of the value. Returning "" there means the message
// is rendered exactly once: the default struct representation would repeat the
// command and output a second time, and so would returning Error() here.
func (e *commandError) GomegaString() string { return "" }

// Run executes the provided command within this context.
//
// On failure it returns a compact, single-line error: the command, the exit
// status and the salient line of output. The full output goes to the Ginkgo
// writer instead. Returning the output wrapped with %w used to render the
// whole *exec.ExitError through Gomega -- the same message repeated several
// times, escaped, followed by a ProcessState and rusage dump -- for every
// failed kubectl call.
func Run(cmd *exec.Cmd) (string, error) {
	dir, _ := GetProjectDir()
	cmd.Dir = dir

	if err := os.Chdir(cmd.Dir); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "chdir dir: %q\n", err)
	}

	cmd.Env = append(os.Environ(), "GO111MODULE=on")
	command := strings.Join(cmd.Args, " ")
	if os.Getenv(TraceEnvVar) != "" {
		_, _ = fmt.Fprintf(GinkgoWriter, "running: %q\n", command)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "command failed: %s\n%s\n", command, string(output))
		return string(output), &commandError{
			command: command,
			status:  err.Error(),
			summary: SummarizeOutput(string(output)),
		}
	}

	return string(output), nil
}

// UninstallCertManager uninstalls the cert manager
func UninstallCertManager() {
	url := fmt.Sprintf(certmanagerURLTmpl, certmanagerVersion)
	cmd := exec.Command("kubectl", "delete", "-f", url)
	if _, err := Run(cmd); err != nil {
		warnError(err)
	}

	// Delete leftover leases in kube-system (not cleaned by default)
	kubeSystemLeases := []string{
		"cert-manager-cainjector-leader-election",
		"cert-manager-controller",
	}
	for _, lease := range kubeSystemLeases {
		cmd = exec.Command("kubectl", "delete", "lease", lease,
			"-n", "kube-system", "--ignore-not-found", "--force", "--grace-period=0")
		if _, err := Run(cmd); err != nil {
			warnError(err)
		}
	}
}

// InstallCertManager installs the cert manager bundle.
func InstallCertManager() error {
	url := fmt.Sprintf(certmanagerURLTmpl, certmanagerVersion)
	cmd := exec.Command("kubectl", "apply", "-f", url)
	if _, err := Run(cmd); err != nil {
		return err
	}
	// Wait for cert-manager-webhook to be ready, which can take time if cert-manager
	// was re-installed after uninstalling on a cluster.
	cmd = exec.Command("kubectl", "wait", "deployment.apps/cert-manager-webhook",
		"--for", "condition=Available",
		"--namespace", "cert-manager",
		"--timeout", "5m",
	)

	_, err := Run(cmd)
	return err
}

// IsCertManagerCRDsInstalled checks if any Cert Manager CRDs are installed
// by verifying the existence of key CRDs related to Cert Manager.
func IsCertManagerCRDsInstalled() bool {
	// List of common Cert Manager CRDs
	certManagerCRDs := []string{
		"certificates.cert-manager.io",
		"issuers.cert-manager.io",
		"clusterissuers.cert-manager.io",
		"certificaterequests.cert-manager.io",
		"orders.acme.cert-manager.io",
		"challenges.acme.cert-manager.io",
	}

	// Execute the kubectl command to get all CRDs
	cmd := exec.Command("kubectl", "get", "crds")
	output, err := Run(cmd)
	if err != nil {
		return false
	}

	// Check if any of the Cert Manager CRDs are present
	crdList := GetNonEmptyLines(output)
	for _, crd := range certManagerCRDs {
		for _, line := range crdList {
			if strings.Contains(line, crd) {
				return true
			}
		}
	}

	return false
}

// LoadImageToKindClusterWithName loads a local docker image to the kind cluster
func LoadImageToKindClusterWithName(name string) error {
	cluster := defaultKindCluster
	if v, ok := os.LookupEnv("KIND_CLUSTER"); ok {
		cluster = v
	}
	kindOptions := []string{"load", "docker-image", name, "--name", cluster}
	kindBinary := defaultKindBinary
	if v, ok := os.LookupEnv("KIND"); ok {
		kindBinary = v
	}
	cmd := exec.Command(kindBinary, kindOptions...)
	_, err := Run(cmd)
	return err
}

// GetNonEmptyLines converts given command output string into individual objects
// according to line breakers, and ignores the empty elements in it.
func GetNonEmptyLines(output string) []string {
	var res []string
	elements := strings.SplitSeq(output, "\n")
	for element := range elements {
		if element != "" {
			res = append(res, element)
		}
	}

	return res
}

// GetProjectDir will return the directory where the project is
func GetProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return wd, fmt.Errorf("failed to get current working directory: %w", err)
	}
	wd = strings.ReplaceAll(wd, "/test/e2e", "")
	return wd, nil
}

// ParseJSON parses JSON output into the provided struct
func ParseJSON(jsonStr string, v any) error {
	decoder := strings.NewReader(jsonStr)
	if err := json.NewDecoder(decoder).Decode(v); err != nil {
		return fmt.Errorf("failed to parse JSON: %w", err)
	}
	return nil
}

// UncommentCode searches for target in the file and remove the comment prefix
// of the target content. The target content may span multiple lines.
func UncommentCode(filename, target, prefix string) error {
	// false positive
	// nolint:gosec
	content, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read file %q: %w", filename, err)
	}
	strContent := string(content)

	idx := strings.Index(strContent, target)
	if idx < 0 {
		return fmt.Errorf("unable to find the code %q to be uncomment", target)
	}

	out := new(bytes.Buffer)
	_, err = out.Write(content[:idx])
	if err != nil {
		return fmt.Errorf("failed to write to output: %w", err)
	}

	scanner := bufio.NewScanner(bytes.NewBufferString(target))
	if !scanner.Scan() {
		return nil
	}
	for {
		if _, err = out.WriteString(strings.TrimPrefix(scanner.Text(), prefix)); err != nil {
			return fmt.Errorf("failed to write to output: %w", err)
		}
		// Avoid writing a newline in case the previous line was the last in target.
		if !scanner.Scan() {
			break
		}
		if _, err = out.WriteString("\n"); err != nil {
			return fmt.Errorf("failed to write to output: %w", err)
		}
	}

	if _, err = out.Write(content[idx+len(target):]); err != nil {
		return fmt.Errorf("failed to write to output: %w", err)
	}

	// false positive
	// nolint:gosec
	if err = os.WriteFile(filename, out.Bytes(), 0644); err != nil {
		return fmt.Errorf("failed to write file %q: %w", filename, err)
	}

	return nil
}
