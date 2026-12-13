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

package v1alpha1_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meridio2v1alpha1 "github.com/nordix/meridio-2/api/v1alpha1"
)

// baseDistributionGroup returns a minimal valid DistributionGroup. Callers set
// spec.trafficEligibility before creating it. The type is set explicitly so the
// spec is never zero: Spec is omitzero, and the root CEL rules fail on an
// object without a spec.
func baseDistributionGroup(name string) *meridio2v1alpha1.DistributionGroup {
	return &meridio2v1alpha1.DistributionGroup{
		Name: name, Namespace: "default",
		Spec: meridio2v1alpha1.DistributionGroupSpec{Type: meridio2v1alpha1.DistributionGroupTypeMaglev},
	}
}

func TestDistributionGroupTrafficEligibilityValidation(t *testing.T) {
	k8sClient := setupEnvTest(t, &meridio2v1alpha1.DistributionGroup{})
	ctx := context.Background()

	// createAndGet creates the object and reads it back from the API server,
	// so assertions see what was stored rather than what was sent.
	createAndGet := func(t *testing.T, dg *meridio2v1alpha1.DistributionGroup) *meridio2v1alpha1.DistributionGroup {
		t.Helper()
		require.NoError(t, k8sClient.Create(ctx, dg))
		got := &meridio2v1alpha1.DistributionGroup{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(dg), got))
		return got
	}

	t.Run("omitted trafficEligibility stays omitted", func(t *testing.T) {
		got := createAndGet(t, baseDistributionGroup("te-omitted"))
		assert.Nil(t, got.Spec.TrafficEligibility)
	})

	t.Run("trafficEligibility without matches rejected", func(t *testing.T) {
		obj := fromYAML(t, `
apiVersion: meridio-2.nordix.org/v1alpha1
kind: DistributionGroup
metadata:
  name: te-empty
  namespace: default
spec:
  trafficEligibility: {}
`)
		err := k8sClient.Create(ctx, obj)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.trafficEligibility.matches")
	})

	t.Run("matches item with empty conditions rejected", func(t *testing.T) {
		dg := baseDistributionGroup("te-empty-conditions")
		dg.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
			Matches: []meridio2v1alpha1.EndpointMatch{
				{Conditions: &meridio2v1alpha1.EndpointConditionMatch{}},
			},
		}

		err := k8sClient.Create(ctx, dg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.trafficEligibility.matches[0].conditions")
	})

	t.Run("empty matches list rejected", func(t *testing.T) {
		// Send it raw so the request carries an explicit empty list.
		obj := fromYAML(t, `
apiVersion: meridio-2.nordix.org/v1alpha1
kind: DistributionGroup
metadata:
  name: te-empty-matches
  namespace: default
spec:
  trafficEligibility:
    matches: []
`)
		err := k8sClient.Create(ctx, obj)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.trafficEligibility.matches")
	})

	t.Run("matches item without criteria accepted, every endpoint eligible", func(t *testing.T) {
		dg := baseDistributionGroup("te-empty-entry")
		dg.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
			Matches: []meridio2v1alpha1.EndpointMatch{{}},
		}

		got := createAndGet(t, dg)
		require.NotNil(t, got.Spec.TrafficEligibility)
		require.Len(t, got.Spec.TrafficEligibility.Matches, 1)
		assert.Nil(t, got.Spec.TrafficEligibility.Matches[0].Conditions)
	})

	t.Run("single condition accepted without defaulting the other", func(t *testing.T) {
		dg := baseDistributionGroup("te-single")
		dg.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{
			Matches: []meridio2v1alpha1.EndpointMatch{
				{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: new(true)}},
			},
		}

		got := createAndGet(t, dg)
		require.NotNil(t, got.Spec.TrafficEligibility)
		require.Len(t, got.Spec.TrafficEligibility.Matches, 1)
		conds := got.Spec.TrafficEligibility.Matches[0].Conditions
		require.NotNil(t, conds)
		assert.Equal(t, new(true), conds.Serving)
		assert.Nil(t, conds.Terminating, "an unset condition must not be defaulted")
	})

	t.Run("multiple matches accepted in order", func(t *testing.T) {
		dg := baseDistributionGroup("te-multiple")
		want := []meridio2v1alpha1.EndpointMatch{
			{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: new(true)}},
			{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Terminating: new(true)}},
			{Conditions: &meridio2v1alpha1.EndpointConditionMatch{Serving: new(false), Terminating: new(false)}},
		}
		dg.Spec.TrafficEligibility = &meridio2v1alpha1.TrafficEligibility{Matches: want}

		got := createAndGet(t, dg)
		require.NotNil(t, got.Spec.TrafficEligibility)
		assert.Equal(t, want, got.Spec.TrafficEligibility.Matches)
	})
}
