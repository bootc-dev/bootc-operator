// SPDX-License-Identifier: Apache-2.0

package e2eutil

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// laneEnv is the environment variable that restricts a run to some
// test classes.
const laneEnv = "E2E_LANE"

// class says how an e2e test may share the cluster with other tests.
// Every test that needs a cluster declares one by calling ParallelSafe,
// Disruptive or Exclusive.
type class string

const (
	// classParallel tests change nothing that other tests depend on.
	classParallel class = "parallel"
	// classDisruptive tests change state that other tests depend on,
	// such as the operator deployment or shared registry credentials.
	classDisruptive class = "disruptive"
	// classExclusive tests leave shared state alone but need the
	// machine's resources to themselves.
	classExclusive class = "exclusive"
)

var allClasses = []class{classParallel, classDisruptive, classExclusive}

// ParallelSafe declares that t changes nothing other tests depend on,
// and lets it run alongside other parallel tests. Call it after
// Providers and before provisioning anything.
func ParallelSafe(t *testing.T) {
	t.Helper()
	requireLane(t, classParallel)
	t.Parallel()
}

// Disruptive declares that t changes state other tests depend on, so it
// runs on its own before the parallel tests start. reason names that
// state. Call it after Providers and before provisioning anything.
func Disruptive(t *testing.T, reason string) {
	t.Helper()
	requireLane(t, classDisruptive)
	t.Logf("not parallel (%s): %s", classDisruptive, reason)
}

// Exclusive declares that t leaves shared state alone but cannot share
// the machine with another test, so it runs on its own before the
// parallel tests start. reason names the scarce resource. Call it after
// Providers and before provisioning anything.
func Exclusive(t *testing.T, reason string) {
	t.Helper()
	requireLane(t, classExclusive)
	t.Logf("not parallel (%s): %s", classExclusive, reason)
}

// requireLane skips t unless c is selected by E2E_LANE.
func requireLane(t *testing.T, c class) {
	t.Helper()

	value := os.Getenv(laneEnv)
	selected, err := parseLane(value)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(selected, c) {
		t.Skipf("class %q is not in %s=%q", c, laneEnv, value)
	}
}

// parseLane interprets the E2E_LANE value: a comma-separated list of
// the classes to run. An empty value selects every class.
func parseLane(value string) ([]class, error) {
	if value == "" {
		return allClasses, nil
	}

	var selected []class
	for name := range strings.SplitSeq(value, ",") {
		c := class(strings.TrimSpace(name))
		if !slices.Contains(allClasses, c) {
			return nil, fmt.Errorf(
				"invalid %s value %q: %q is not one of %v",
				laneEnv,
				value,
				c,
				allClasses,
			)
		}
		selected = append(selected, c)
	}
	return selected, nil
}
