package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

// These tests run the shoot delete path against a fake API. After a DELETE,
// the shoot's last_operation is often still the previous operation, and a
// repeated DELETE answers 409 while the first is in progress; both were seen
// live on public/Sto2 (2026-12-03).

// fakeShootReply is one scripted answer of the fake shoot API.
type fakeShootReply struct {
	status int
	body   string
}

// gone is the API's answer once the shoot no longer exists.
var gone = fakeShootReply{status: http.StatusNotFound, body: `{"error":{"code":404,"message":"Shoot not found"}}`}

// shootWithLastOp is a shoot whose last operation has the given type, state and progress.
func shootWithLastOp(opType, state string, progress int) fakeShootReply {
	return fakeShootReply{status: http.StatusOK, body: fmt.Sprintf(
		`{"name":"plan-probe","last_operation":{"type":%q,"state":%q,"progress":%d,"description":"test","last_update_time":"2026-12-03T10:00:00Z"}}`,
		opType, state, progress)}
}

// fakeShootAPI answers DELETE with deleteReply and each GET with the next of
// getReplies, repeating the last one.
type fakeShootAPI struct {
	mu          sync.Mutex
	deleteReply fakeShootReply
	getReplies  []fakeShootReply
	gets        int
	deletes     int
}

func (f *fakeShootAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reply fakeShootReply
	switch r.Method {
	case http.MethodDelete:
		f.deletes++
		reply = f.deleteReply
	case http.MethodGet:
		i := min(f.gets, len(f.getReplies)-1)
		f.gets++
		reply = f.getReplies[i]
	default:
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.status)
	_, _ = w.Write([]byte(reply.body))
}

func (f *fakeShootAPI) getCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets
}

// fastShootPolling makes the wait poll the fake API every few milliseconds.
func fastShootPolling(t *testing.T) {
	t.Helper()
	old := shootReconcilePollInterval
	shootReconcilePollInterval = 5 * time.Millisecond
	t.Cleanup(func() { shootReconcilePollInterval = old })
}

func TestWaitForShootDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replies  []fakeShootReply
		wantErr  string // empty: success
		minPolls int    // the wait must have kept polling at least this often
	}{
		{
			name:     "a reconcile the delete aborted keeps polling",
			replies:  []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 0), shootWithLastOp("Delete", "Processing", 30), gone},
			minPolls: 3,
		},
		{
			name:     "a finished reconcile keeps polling",
			replies:  []fakeShootReply{shootWithLastOp("Reconcile", "Succeeded", 100), gone},
			minPolls: 2,
		},
		{
			name:     "a finished delete still waits for the 404",
			replies:  []fakeShootReply{shootWithLastOp("Delete", "Succeeded", 100), gone},
			minPolls: 2,
		},
		{
			name:     "404 is success",
			replies:  []fakeShootReply{gone},
			minPolls: 1,
		},
		{
			name:    "a failed delete is an error",
			replies: []fakeShootReply{shootWithLastOp("Delete", "Failed", 50)},
			wantErr: "Shoot deletion failed",
		},
		{
			// Seen live: Delete/Aborted resumed by itself after about 80 seconds,
			// and Delete/Error ("Operation will be retried") during a seed outage
			// finished once the seed recovered.
			name: "an aborted or erroring delete keeps polling",
			replies: []fakeShootReply{
				shootWithLastOp("Delete", "Aborted", 98), shootWithLastOp("Delete", "Processing", 97),
				shootWithLastOp("Delete", "Error", 97), shootWithLastOp("Delete", "Processing", 91), gone,
			},
			minPolls: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastShootPolling(t)
			fake := &fakeShootAPI{getReplies: tc.replies}
			cfg := newTestConfig(t, fake)

			diags := WaitForShootReconcile(context.Background(), cfg.Client, "public", "Sto2", "proj-1234", "plan-probe", true)

			if tc.wantErr == "" && diags.HasError() {
				t.Fatalf("wait failed: %v", diags)
			}
			if tc.wantErr != "" && (!diags.HasError() || diags.Errors()[0].Summary() != tc.wantErr) {
				t.Fatalf("diagnostics = %v, want error %q", diags, tc.wantErr)
			}
			if got := fake.getCount(); got < tc.minPolls {
				t.Errorf("polled %d times, want at least %d", got, tc.minPolls)
			}
		})
	}
}

// TestWaitForShootReconcileUnchanged guards the create and update path, which
// still ends on a Succeeded operation at 100 and fails on an aborted one.
func TestWaitForShootReconcileUnchanged(t *testing.T) {
	fastShootPolling(t)

	fake := &fakeShootAPI{getReplies: []fakeShootReply{shootWithLastOp("Reconcile", "Succeeded", 100)}}
	cfg := newTestConfig(t, fake)
	if diags := WaitForShootReconcile(context.Background(), cfg.Client, "public", "Sto2", "proj-1234", "plan-probe", false); diags.HasError() {
		t.Fatalf("reconcile wait failed: %v", diags)
	}

	fake = &fakeShootAPI{getReplies: []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 10)}}
	cfg = newTestConfig(t, fake)
	diags := WaitForShootReconcile(context.Background(), cfg.Client, "public", "Sto2", "proj-1234", "plan-probe", false)
	if !diags.HasError() || diags.Errors()[0].Summary() != "Shoot reconciliation failed" {
		t.Fatalf("diagnostics = %v, want Shoot reconciliation failed", diags)
	}
}

var alreadyMarked = fakeShootReply{status: http.StatusConflict, body: `{"error":{"code":409,"message":"Shoot is already marked for deletion"}}`}

func TestShootDelete(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deleteReply fakeShootReply
		getReplies  []fakeShootReply
		wantErr     string
	}{
		{
			name:        "accepted delete waits for the 404",
			deleteReply: fakeShootReply{status: http.StatusAccepted, body: `{}`},
			getReplies:  []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 0), gone},
		},
		{
			name:        "409 while a delete runs waits for the 404",
			deleteReply: alreadyMarked,
			getReplies:  []fakeShootReply{shootWithLastOp("Delete", "Processing", 40), shootWithLastOp("Delete", "Processing", 80), gone},
		},
		{
			name:        "409 before the delete shows in last_operation is matched on its message",
			deleteReply: alreadyMarked,
			getReplies:  []fakeShootReply{shootWithLastOp("Reconcile", "Aborted", 0), gone},
		},
		{
			name:        "409 when the shoot is already gone",
			deleteReply: alreadyMarked,
			getReplies:  []fakeShootReply{gone},
		},
		{
			name:        "another 409 is still an error",
			deleteReply: fakeShootReply{status: http.StatusConflict, body: `{"error":{"code":409,"message":"Shoot is being migrated"}}`},
			getReplies:  []fakeShootReply{shootWithLastOp("Reconcile", "Processing", 50)},
			wantErr:     "API error 409",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fastShootPolling(t)
			fake := &fakeShootAPI{deleteReply: tc.deleteReply, getReplies: tc.getReplies}
			cfg := newTestConfig(t, fake)
			cfg.ProjectID = "proj-1234"

			sch := shootSchema(t).Schema
			ty := newShootPlanTypes(t)
			req := fwresource.DeleteRequest{State: tfsdk.State{Raw: ty.existingShoot(), Schema: sch}}
			resp := &fwresource.DeleteResponse{State: tfsdk.State{Raw: ty.existingShoot(), Schema: sch}}

			(&GardenerShootResource{config: cfg}).Delete(context.Background(), req, resp)

			if tc.wantErr == "" && resp.Diagnostics.HasError() {
				t.Fatalf("delete failed: %v", resp.Diagnostics)
			}
			if tc.wantErr != "" {
				if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Summary(), tc.wantErr) {
					t.Fatalf("diagnostics = %v, want error %q", resp.Diagnostics, tc.wantErr)
				}
				return
			}
			// success means the shoot answered 404: every scripted GET was used
			if got := fake.getCount(); got < len(tc.getReplies) {
				t.Errorf("delete returned after %d GETs, before the shoot answered 404 (want %d)", got, len(tc.getReplies))
			}
		})
	}
}
