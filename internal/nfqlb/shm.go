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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// shmName returns the name of the shared-memory segment backing the instance
// called name. This is the name passed to nfqlb (--shm, flow-set --target) and
// reported back by flow-list as the flow's user_ref. Instance names
// (DistributionGroup names) are used everywhere else, e.g. in logs and metrics.
func shmName(name string) string {
	return shmPrefix + name
}

// shmName returns the name of this instance's shared-memory segment.
func (s *Instance) shmName() string {
	return shmName(s.name)
}

// removeStaleShm deletes every shared-memory segment this package owns (name
// starting with shmPrefix) from shmDir, and returns the names it removed.
//
// It must run in Start before running is set and before nfqlb flowlb is
// launched. AddInstance refuses to run until running is set, so no segment can
// be created concurrently, and every owned segment found here is left over from
// a previous lifetime of this container. None of that content is ever reused,
// whether or not its DistributionGroup still exists:
//   - instance state lives only in memory and starts empty, so AddInstance
//     always runs `nfqlb init` again, which opens the segment with
//     O_CREAT|O_TRUNC and rewrites all of it;
//   - the new flowlb process maps a segment only once a flow targets it, and
//     flows are only set on tracked instances.
//
// Without this, the segments of DistributionGroups deleted while the container
// was down, or whose deletion failed before a restart, stay for the Pod's
// lifetime. The Pod's /dev/shm is small (a 64 MiB tmpfs by default with
// containerd, about 15 instances at the default maxEndpoints), so a few leaked
// segments make every later `nfqlb init` fail with ENOSPC.
//
// This relies on instance segments never having to survive a container restart.
// Files without the prefix are never touched: the Pod's /dev/shm is shared with
// its other containers, and flowlb creates segments of its own.
func (nfqlb *NFQueueLoadBalancer) removeStaleShm() ([]string, error) {
	entries, err := os.ReadDir(nfqlb.shmDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", nfqlb.shmDir, err)
	}

	var removed []string
	var errs []error

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), shmPrefix) {
			continue
		}
		if err := nfqlb.removeShm(entry.Name()); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, entry.Name())
	}

	return removed, errors.Join(errs...)
}

// removeShm removes the shared-memory segment called name from shmDir. A
// segment that does not exist is not an error.
func (nfqlb *NFQueueLoadBalancer) removeShm(name string) error {
	err := os.Remove(filepath.Join(nfqlb.shmDir, name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove shm segment %q: %w", name, err)
	}
	return nil
}
