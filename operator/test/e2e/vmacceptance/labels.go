// Package vmacceptance is the plumbing behind the VMEnvironment P2 acceptance
// specs in the parent e2e package: a typed client, the environment lifecycle,
// SSH and application-port transports, cluster preconditions, and the evidence
// collector that records one command and output summary per acceptance item.
//
// Like test/e2e/devenv it imports neither Ginkgo nor Gomega: every helper
// returns a value or an error, and the specs decide what a failure means.
package vmacceptance

import "fmt"

// LabelAcceptance is on every spec this suite contributes. TestE2E filters it
// out unless the caller names a filter explicitly or runs the vm-e2e target.
const LabelAcceptance = "vm-acceptance"

// LabelItem selects one P2 acceptance item from the requirements document
// (§4, items 1-20). It is zero-padded so lexical and numeric order agree.
func LabelItem(n int) string {
	return fmt.Sprintf("acceptance:%02d", n)
}

// Device and feature labels gate the specs that need hardware or cluster
// capabilities the base suite does not require.
const (
	// LabelGPU marks item 7 (MetaX GPU passthrough).
	LabelGPU = "device:gpu"
	// LabelRDMA marks item 8 (RoCE VF and ib_write_bw).
	LabelRDMA = "device:rdma"
	// LabelUnderlay marks the fixed-address underlay items (6's IP half and 9).
	LabelUnderlay = "device:underlay"
	// LabelMigration marks the successful live-migration half of item 17.
	LabelMigration = "feature:migration"
	// LabelDisruptive marks specs that restart the controller or delete derived
	// objects to test convergence (item 15).
	LabelDisruptive = "disruptive"
	// LabelFault marks the fault-injection specs (item 14).
	LabelFault = "fault-injection"
	// LabelManual marks a spec that covers only the API-observable part of an
	// item whose user-facing step is manual (console UI in item 3).
	LabelManual = "manual-step"
)
