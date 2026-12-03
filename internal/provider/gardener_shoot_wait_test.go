package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestIsRetriableStatus is a unit test: it calls our function directly with made-up
// inputs and checks the outputs. No Terraform, no API, no cluster, no quota needed.
//
// It also acts as a regression guard for the bug where the empty `case 403:` /
// `case 429:` clauses made those statuses return false (Go switch cases don't fall
// through). On the old code this test FAILS; on the fixed code it passes.
func TestIsRetriableStatus(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{403, true}, // Forbidden IP after wake-from-sleep — must retry
		{429, true}, // Too Many Requests — must retry
		{502, true},
		{503, true},
		{504, true},
		{200, false}, // success is not "retriable"
		{404, false}, // not found
		{500, false}, // intentionally not retried
	}

	for _, c := range cases {
		if got := isRetriableStatus(c.status); got != c.want {
			t.Errorf("isRetriableStatus(%d) = %v, want %v", c.status, got, c.want)
		}
	}
}

// shootWithLastErrors is a shoot whose last operation failed with the given
// Gardener error code.
func shootWithLastErrors(opType, state, code, description string) fakeShootReply {
	return fakeShootReply{status: http.StatusOK, body: fmt.Sprintf(
		`{"name":"plan-probe","last_operation":{"type":%q,"state":%q,"progress":40,"description":"test","last_update_time":"2026-12-03T10:00:00Z"},`+
			`"status":{"conditions":[],"constraints":[],"is_hibernated":false,"last_errors":[{"codes":[%q],"description":%q,"task_id":"t","last_update_time":"2026-12-03T10:00:00Z"}]}}`,
		opType, state, code, description)}
}

// TestWaitForShootReconcile covers the create and update wait. Gardener retries
// an operation in Error and usually replaces an Aborted one, so only Failed
// ends the wait with an error. Failing on the others tainted a cluster that was
// still being created, and the next apply would recreate it.
func TestWaitForShootReconcile(t *testing.T) {
	for _, tc := range []struct {
		name       string
		replies    []fakeShootReply
		wantErr    string // empty: success
		wantDetail string // must appear in the error's detail
		minPolls   int
	}{
		{
			name:     "succeeded at 100 is success",
			replies:  []fakeShootReply{shootWithLastOp("Reconcile", "Succeeded", 100)},
			minPolls: 1,
		},
		{
			// Seen live: every shoot in a project showed Error ("Operation will
			// be retried") during an 8-minute seed outage, then recovered.
			name:     "a create in Error keeps polling until it succeeds",
			replies:  []fakeShootReply{shootWithLastOp("Create", "Error", 40), shootWithLastOp("Create", "Processing", 60), shootWithLastOp("Create", "Succeeded", 100)},
			minPolls: 3,
		},
		{
			name:     "an aborted reconcile keeps polling until a newer one succeeds",
			replies:  []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 98), shootWithLastOp("Reconcile", "Succeeded", 100)},
			minPolls: 2,
		},
		{
			name:       "an aborted reconcile replaced by a delete stops",
			replies:    []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 98), shootWithLastOp("Delete", "Processing", 10)},
			wantErr:    "Shoot is being deleted",
			wantDetail: "being deleted",
			minPolls:   2,
		},
		{
			name:       "a failed create is an error with Gardener's error codes",
			replies:    []fakeShootReply{shootWithLastErrors("Create", "Failed", "ERR_INFRA_QUOTA_EXCEEDED", "quota exceeded for floating IPs")},
			wantErr:    "Shoot reconciliation failed",
			wantDetail: "[ERR_INFRA_QUOTA_EXCEEDED] quota exceeded for floating IPs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastShootPolling(t)
			fake := &fakeShootAPI{getReplies: tc.replies}
			cfg := newTestConfig(t, fake)

			diags := WaitForShootReconcile(context.Background(), cfg.Client, "public", "Sto2", "proj-1234", "plan-probe", false)

			if tc.wantErr == "" && diags.HasError() {
				t.Fatalf("wait failed: %v", diags)
			}
			if tc.wantErr != "" {
				if !diags.HasError() || diags.Errors()[0].Summary() != tc.wantErr {
					t.Fatalf("diagnostics = %v, want error %q", diags, tc.wantErr)
				}
				if !strings.Contains(diags.Errors()[0].Detail(), tc.wantDetail) {
					t.Errorf("error detail = %q, want it to contain %q", diags.Errors()[0].Detail(), tc.wantDetail)
				}
			}
			if got := fake.getCount(); got < tc.minPolls {
				t.Errorf("polled %d times, want at least %d", got, tc.minPolls)
			}
		})
	}
}

// TestWaitForShootReconcileTimeoutSaysWhere checks that a wait that never
// settles ends at the timeout, naming the last operation and errors it saw.
func TestWaitForShootReconcileTimeoutSaysWhere(t *testing.T) {
	fastShootPolling(t)
	old := shootReconcileTimeout
	shootReconcileTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shootReconcileTimeout = old })

	fake := &fakeShootAPI{getReplies: []fakeShootReply{
		shootWithLastErrors("Create", "Error", "ERR_INFRA_DEPENDENCIES", "seed has failing conditions; Operation will be retried"),
	}}
	cfg := newTestConfig(t, fake)

	diags := WaitForShootReconcile(context.Background(), cfg.Client, "public", "Sto2", "proj-1234", "plan-probe", false)
	if !diags.HasError() || diags.Errors()[0].Summary() != "Timeout waiting for shoot reconciliation" {
		t.Fatalf("diagnostics = %v, want a timeout", diags)
	}
	for _, want := range []string{"Create, Error, 40%", "[ERR_INFRA_DEPENDENCIES] seed has failing conditions"} {
		if !strings.Contains(diags.Errors()[0].Detail(), want) {
			t.Errorf("timeout detail = %q, want it to contain %q", diags.Errors()[0].Detail(), want)
		}
	}
}
