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

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"
)

// blockUntilDone mimics both a healthy nfqlb.Start and controller-runtime's
// manager.Start: run until ctx is cancelled, then return nil.
func blockUntilDone(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// runWithTimeout calls runUntilFailure and fails the test if it does not return.
func runWithTimeout(t *testing.T, parent context.Context, startNFQLB, startManager func(context.Context) error) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- runUntilFailure(parent, startNFQLB, startManager) }()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("runUntilFailure did not return")
		return nil
	}
}

func TestRunUntilFailureReturnsNFQLBError(t *testing.T) {
	errNFQLB := errors.New("nfqlb flowlb terminated ; signal: killed")
	failNFQLB := func(context.Context) error { return errNFQLB }

	err := runWithTimeout(t, context.Background(), failNFQLB, blockUntilDone)
	if !errors.Is(err, errNFQLB) {
		t.Fatalf("expected the NFQLB failure to be returned so the process exits non-zero, got %v", err)
	}
}

func TestRunUntilFailureReturnsNilOnShutdownSignal(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())

	managerStarted := make(chan struct{})
	startManager := func(ctx context.Context) error {
		close(managerStarted)
		return blockUntilDone(ctx)
	}

	done := make(chan error, 1)
	go func() { done <- runUntilFailure(parent, blockUntilDone, startManager) }()

	<-managerStarted
	cancelParent() // what ctrl.SetupSignalHandler does on SIGTERM/SIGINT

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil on a deliberate shutdown, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runUntilFailure did not return")
	}
}

func TestRunUntilFailureReturnsManagerError(t *testing.T) {
	errManager := errors.New("runnable failed")
	failManager := func(context.Context) error { return errManager }

	err := runWithTimeout(t, context.Background(), blockUntilDone, failManager)
	if !errors.Is(err, errManager) {
		t.Fatalf("expected the manager error to be returned, got %v", err)
	}
}
