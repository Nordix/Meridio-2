/*
Copyright (c) 2024-2026 OpenInfra Foundation Europe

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

const (
	ownfw             = 0
	nfqlbCmd          = "nfqlb"
	tableName         = "table-nfqlb"
	chainName         = "nfqlb"
	localChainName    = "nfqlb-local"
	ipv4VIPSetName    = "ipv4-vips"
	ipv6VIPSetName    = "ipv6-vips"
	maglevMMultiplier = 100
	defaultQLength    = 1024
	defaultMaxTargets = 100
	rulePriority      = 32000

	// shmPrefix is prepended to an instance (DistributionGroup) name to form
	// the name of its nfqlb shared-memory segment. It marks the segments this
	// package owns, so removeStaleShm can tell them apart from the segments
	// nfqlb flowlb creates for itself (ftshm, nfqlb-trace) and from anything
	// else in the Pod's shared /dev/shm. Two characters keep every valid
	// DistributionGroup name (at most 253 characters) within maxShmNameLen.
	shmPrefix = "m-"
	// maxShmNameLen is NAME_MAX, the longest file name shm_open(3) accepts.
	maxShmNameLen = 255
	// defaultShmDir is where shm_open(3) creates POSIX shared-memory objects
	// on Linux.
	defaultShmDir = "/dev/shm"
)

// DefaultFwmarkBase is the default base fwmark value.
// Layout: +0=nolb, +1=notargets, +2..=NFQLB instance offsets.
const DefaultFwmarkBase = 5000

// Full-range port tokens. A flow whose port set covers all ports is expressed to
// nfqlb by omitting the --sports/--dports flag entirely (see anyPortRange). These
// constants are the two spellings the rest of the code base recognizes as
// "all ports" and are shared so the controller and webhook cannot drift:
//   - AnyPort ("any"): the user-facing spelling documented on the L34Route API.
//   - MaxPortRange ("0-65535"): the explicit full range; the value anyPortRange
//     matches on after normalization.
const (
	AnyPort      = "any"
	MaxPortRange = "0-65535"
)

// MaxOffset is the upper bound for fwmark/routing table IDs to prevent
// unbounded allocation. Supports ~950 DGs with maxTargets=100.
const MaxOffset = 100000

// DefaultQueue is the default NFQUEUE range used by NFQLB.
const DefaultQueue = "0:3"
