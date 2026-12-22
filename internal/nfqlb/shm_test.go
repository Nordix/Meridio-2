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

package nfqlb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writeFiles creates empty files with the given names in dir.
func writeFiles(dir string, names ...string) {
	for _, name := range names {
		Expect(os.WriteFile(filepath.Join(dir, name), nil, 0o600)).To(Succeed())
	}
}

// listDir returns the names of the entries in dir.
func listDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	Expect(err).ToNot(HaveOccurred())
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// writeStub writes an executable shell script standing in for the nfqlb binary.
func writeStub(dir, body string) string {
	path := filepath.Join(dir, "nfqlb-stub.sh")
	Expect(os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755)).To(Succeed())
	return path
}

var _ = Describe("removeStaleShm", func() {
	var (
		lb     *NFQueueLoadBalancer
		shmDir string
	)

	BeforeEach(func() {
		var err error
		lb, err = New(WithNFQLBPath("/bin/true"))
		Expect(err).ToNot(HaveOccurred())
		shmDir = GinkgoT().TempDir()
		lb.shmDir = shmDir
	})

	It("removes owned segments and leaves everything else alone", func() {
		// ftshm and nfqlb-trace are created by nfqlb flowlb itself; dg-1 is an
		// unprefixed name as used before the prefix was introduced, and other
		// containers in the Pod share /dev/shm.
		writeFiles(shmDir, "m-dg-1", "m-dg-2", "ftshm", "nfqlb-trace", "dg-1", "other")
		Expect(os.Mkdir(filepath.Join(shmDir, "m-dir"), 0o700)).To(Succeed())

		removed, err := lb.removeStaleShm()
		Expect(err).ToNot(HaveOccurred())
		Expect(removed).To(ConsistOf("m-dg-1", "m-dg-2"))
		Expect(listDir(shmDir)).To(ConsistOf("ftshm", "nfqlb-trace", "dg-1", "other", "m-dir"))
	})

	It("returns an error and removes nothing when the directory cannot be read", func() {
		lb.shmDir = filepath.Join(shmDir, "missing")

		removed, err := lb.removeStaleShm()
		Expect(err).To(HaveOccurred())
		Expect(removed).To(BeEmpty())
	})
})

var _ = Describe("Start shm cleanup", func() {
	It("removes stale owned segments before nfqlb flowlb is launched", func() {
		dir := GinkgoT().TempDir()
		shmDir := filepath.Join(dir, "shm")
		Expect(os.Mkdir(shmDir, 0o700)).To(Succeed())
		writeFiles(shmDir, "m-dg-gone", "ftshm")

		// The stub records what is in shmDir at the moment flowlb is launched.
		seen := filepath.Join(dir, "seen")
		stub := writeStub(dir, fmt.Sprintf("ls %s > %s\nexit 1\n", shmDir, seen))

		lb, err := New(WithNFQLBPath(stub))
		Expect(err).ToNot(HaveOccurred())
		lb.shmDir = shmDir

		Expect(lb.Start(context.Background())).ToNot(Succeed())

		out, err := os.ReadFile(seen)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.Fields(string(out))).To(ConsistOf("ftshm"),
			"stale owned segments must be gone before flowlb starts")
	})
})

var _ = Describe("shm segment naming", func() {
	It("prefixes the segment name in every nfqlb command and matches flows by it", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		callLog := filepath.Join(dir, "calls")

		// flow-list reports two flows: one targeting this instance's segment,
		// one targeting an unprefixed segment of the same base name, which is
		// not ours and must not be deleted.
		flowList := `[{"Name":"f-own","user_ref":"m-dg-1"},{"Name":"f-other","user_ref":"dg-1"}]`
		stub := writeStub(dir, fmt.Sprintf(
			"echo \"$*\" >> %s\ncase \"$1\" in flow-list) echo '%s';; esac\n", callLog, flowList))

		lb, err := New(WithNFQLBPath(stub))
		Expect(err).ToNot(HaveOccurred())
		lb.running.Store(true)

		inst, err := lb.AddInstance(ctx, "dg-1", WithMaxTargets(4))
		Expect(err).ToNot(HaveOccurred())
		inst.routeCreate = func(int, string) error { return nil }
		inst.routeDelete = func(int, string) error { return nil }

		Expect(inst.AddTarget(ctx, []string{"10.0.0.1"}, 0)).To(Succeed())
		Expect(inst.AddFlow(ctx, &nfqlbFlow{Name: "f-own", Protocols: []string{"tcp"}})).To(Succeed())
		Expect(lb.DeleteInstance(ctx, "dg-1")).To(Succeed())

		data, err := os.ReadFile(callLog)
		Expect(err).ToNot(HaveOccurred())
		calls := strings.Split(strings.TrimSpace(string(data)), "\n")

		Expect(calls).To(ContainElement(ContainSubstring("init --ownfw=0 --shm=m-dg-1 ")))
		Expect(calls).To(ContainElement(HavePrefix("activate --index=0 --shm=m-dg-1 ")))
		Expect(calls).To(ContainElement(ContainSubstring("flow-set --name=f-own --target=m-dg-1 ")))
		Expect(calls).To(ContainElement(HavePrefix("deactivate --index=0 --shm=m-dg-1")))
		Expect(calls).To(ContainElement("delete --shm=m-dg-1"))
		Expect(calls).To(ContainElement("flow-delete --name=f-own"))
		Expect(calls).ToNot(ContainElement("flow-delete --name=f-other"))
		for _, c := range calls {
			Expect(c).ToNot(ContainSubstring("=dg-1"), "unprefixed segment name passed to nfqlb: %q", c)
		}
	})

	It("rejects an instance name whose segment name would exceed NAME_MAX", func() {
		lb, err := New(WithNFQLBPath("/bin/true"))
		Expect(err).ToNot(HaveOccurred())
		lb.running.Store(true)

		// 253 is the longest DistributionGroup name Kubernetes allows.
		_, err = lb.AddInstance(context.Background(), strings.Repeat("a", 253), WithMaxTargets(4))
		Expect(err).ToNot(HaveOccurred())

		_, err = lb.AddInstance(context.Background(), strings.Repeat("b", 254), WithMaxTargets(4))
		Expect(err).To(MatchError(ContainSubstring("too long")))
	})
})

var _ = Describe("AddInstance init failure", func() {
	var (
		dir    string
		shmDir string
	)

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		shmDir = filepath.Join(dir, "shm")
		Expect(os.Mkdir(shmDir, 0o700)).To(Succeed())
	})

	newLB := func(stub string) *NFQueueLoadBalancer {
		lb, err := New(WithNFQLBPath(stub))
		Expect(err).ToNot(HaveOccurred())
		lb.shmDir = shmDir
		lb.running.Store(true)
		return lb
	}

	It("removes the partial segment a failed nfqlb init leaves behind", func() {
		// Mimics `nfqlb init` running out of space on /dev/shm: part of the
		// segment is written, then it fails.
		stub := writeStub(dir, fmt.Sprintf(`for a in "$@"; do case "$a" in --shm=*) name="${a#--shm=}";; esac; done
printf partial > %s/"$name"
echo "createSharedData: No space left on device" >&2
exit 1
`, shmDir))
		writeFiles(shmDir, "m-dg-other", "ftshm")

		lb := newLB(stub)
		_, err := lb.AddInstance(context.Background(), "dg-1", WithMaxTargets(4))
		Expect(err).To(MatchError(ContainSubstring("No space left on device")))

		Expect(listDir(shmDir)).To(ConsistOf("m-dg-other", "ftshm"),
			"only the failed instance's own segment may be removed")
		Expect(lb.instances).ToNot(HaveKey("dg-1"))
	})

	It("reports only the init error when no segment was created", func() {
		lb := newLB("/bin/false")

		_, err := lb.AddInstance(context.Background(), "dg-1", WithMaxTargets(4))
		Expect(err).To(MatchError(HavePrefix("failed init nfqlb")))
		Expect(err.Error()).ToNot(ContainSubstring("remove"))
	})
})
