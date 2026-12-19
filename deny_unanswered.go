package golem

// DenyUnanswered resolves every pending call of a paused run without a
// person: approvals are denied with reason, and external calls receive a
// result stating that no one is available. Use it in an unattended run
// — a batch job or a scheduled agent — so a call that needs a decision
// ends the pause with a readable refusal instead of leaving the run
// waiting forever. An empty reason falls back to a plain message, and a
// nil or empty pending set yields empty results.
func DenyUnanswered(pending *DeferredRequests, reason string) DeferredResults {
	if reason == "" {
		reason = "No one is available to approve this call, so it was not run."
	}
	var results DeferredResults
	if pending == nil {
		return results
	}
	if len(pending.Approvals) > 0 {
		results.Approvals = make(map[string]Approval, len(pending.Approvals))
		for _, call := range pending.Approvals {
			results.Approvals[call.CallID] = Approval{Reason: reason}
		}
	}
	if len(pending.External) > 0 {
		results.External = make(map[string]string, len(pending.External))
		for _, call := range pending.External {
			results.External[call.CallID] = "No result is available: no one is attending this run."
		}
	}
	return results
}
