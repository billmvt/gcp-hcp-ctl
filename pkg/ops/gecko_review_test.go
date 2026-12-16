package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGeckoExecutionStatesHaveDistinctSafeDiagnostics(t *testing.T) {
	cases := []struct{ state, want string }{
		{"FAILED", "workflow failed: not_found"},
		{"CANCELLED", "workflow execution cancelled"},
		{"UNAVAILABLE", "outcome unknown"},
		{"UNRECOGNIZED-PRIVATE", "outcome unknown"},
		{"ACTIVE", "outcome unknown"},
		{"QUEUED", "outcome unknown"},
	}
	for _, deleting := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%v/%s/%s", deleting, format, tc.state), func(t *testing.T) {
					execution := testGeckoExecution
					if !deleting {
						execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
					}
					wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: tc.state, Error: "PRIVATE CONTEXT", ErrorPayload: `{"code":"not_found"}`}}
					cmd, out, _, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
					err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format)
					if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), execution) || strings.Contains(err.Error(), "PRIVATE") || out.Len() != 0 || wf.calls != 1 || wf.waits != 1 {
						t.Fatalf("unsafe state diagnostic: %v", err)
					}
					if tc.state != "FAILED" && strings.Contains(err.Error(), "workflow failed") {
						t.Fatalf("uncertain/cancelled state misreported as failure: %v", err)
					}
					if tc.state == "CANCELLED" && !strings.Contains(err.Error(), "may have taken effect") {
						t.Fatal("cancellation must not imply reversal")
					}
				})
			}
		}
	}
}

func TestGeckoSubmissionDiagnosticsUseOnlyTypedStatus(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		known bool
		want  string
	}{
		{"denied", status.Error(codes.PermissionDenied, "PRIVATE BODY"), false, "rejected: permission_denied"},
		{"not found", status.Error(codes.NotFound, "PRIVATE BODY"), false, "rejected: not_found"},
		{"unauthenticated", status.Error(codes.Unauthenticated, "PRIVATE BODY"), false, "rejected: unauthenticated"},
		{"invalid request", status.Error(codes.InvalidArgument, "PRIVATE BODY"), false, "rejected: invalid_argument"},
		{"wrapped rejection", fmt.Errorf("wrapper: %w", status.Error(codes.PermissionDenied, "PRIVATE BODY")), false, "rejected: permission_denied"},
		{"unavailable", status.Error(codes.Unavailable, "PRIVATE BODY"), false, "outcome unknown"},
		{"server deadline", status.Error(codes.DeadlineExceeded, "PRIVATE BODY"), false, "outcome unknown"},
		{"local deadline", context.DeadlineExceeded, false, "outcome unknown"},
		{"cancelled", context.Canceled, false, "outcome unknown"},
		{"untyped denial", errors.New("PRIVATE permission denied 403"), false, "outcome unknown"},
		{"reference overrides contradictory rejection", status.Error(codes.PermissionDenied, "PRIVATE BODY"), true, "outcome unknown"},
	}
	for _, deleting := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%v/%s/%s", deleting, format, tc.name), func(t *testing.T) {
					execution := ""
					if tc.known {
						execution = testGeckoExecution
						if !deleting {
							execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
						}
					}
					wf := &fakeGeckoWorkflow{execution: execution, executeErr: tc.err}
					cmd, out, _, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
					err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format)
					if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE") || out.Len() != 0 || wf.calls != 1 || wf.waits != 0 {
						t.Fatalf("unsafe submission diagnostic: %v", err)
					}
					if tc.known && !strings.Contains(err.Error(), execution) {
						t.Fatal("lost known reference")
					}
					if !tc.known && strings.Contains(err.Error(), "execution:") {
						t.Fatal("fabricated reference")
					}
					if strings.Contains(tc.want, "rejected:") && (strings.Contains(err.Error(), "outcome unknown") || strings.Contains(err.Error(), "PAM")) {
						t.Fatal("definitive rejection must not imply uncertainty or infer PAM cause")
					}
				})
			}
		}
	}
}

func TestGeckoFollowerNoteRequiresAffirmativeForce(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, flags := range [][]string{nil, {"--force=false"}} {
			t.Run(format+"/"+strings.Join(flags, ""), func(t *testing.T) {
				data := geckoAck("accepted")
				data["note"] = geckoFollowerDeleteNote
				wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
				cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
				args := []string{"rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format}
				err := runGecko(cmd, append(args, flags...)...)
				if err == nil || out.Len() != 0 || wf.calls != 1 || !strings.Contains(err.Error(), testGeckoExecution) {
					t.Fatalf("contradictory follower acknowledgement accepted: %v", err)
				}
			})
		}
	}
}

func TestGeckoForceRequiredSuggestsLeaderBeforeOverride(t *testing.T) {
	wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "FAILED", ErrorPayload: `{"code":"force_required"}`}}
	cmd, _, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
	err := runGecko(cmd, "rolebindings", "binding", "--project-namespace", "kube-customer")
	if err == nil {
		t.Fatal("expected refusal")
	}
	message := err.Error()
	leader, force := strings.Index(message, "leader region"), strings.Index(message, "--force")
	if leader < 0 || force <= leader || !strings.Contains(message, "may recreate") {
		t.Fatalf("missing leader-first recovery: %v", err)
	}
}

func TestGeckoPAMHintsFollowCommandTree(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		for _, lookupError := range []bool{false, true} {
			t.Run(fmt.Sprintf("standalone=%v/error=%v", standalone, lookupError), func(t *testing.T) {
				grants := &fakeGeckoGrants{}
				if lookupError {
					grants.errs = []error{errors.New("PRIVATE lookup")}
				}
				wf := &fakeGeckoWorkflow{}
				cmd, out, _, _ := geckoHarness(true, wf, grants)
				root := &cobra.Command{Use: "osd", SilenceUsage: true, SilenceErrors: true}
				args := []string{"ops", "gecko-delete"}
				prefix := "osd ops pam"
				if standalone {
					root.Use = "osd-ops"
					root.AddCommand(cmd)
					args = []string{"gecko-delete"}
					prefix = "osd-ops pam"
				} else {
					ops := &cobra.Command{Use: "ops"}
					ops.AddCommand(cmd)
					root.AddCommand(ops)
				}
				args = append(args, "rolebindings", "binding", "--project-namespace", "customer", "--pam-entitlement", geckoEntitlement)
				root.SetArgs(args)
				err := root.Execute()
				if err == nil || out.Len() != 0 || wf.calls != 0 || !strings.Contains(err.Error(), prefix) || strings.Contains(err.Error(), "PRIVATE") {
					t.Fatalf("invalid PAM recovery: %v", err)
				}
				for _, context := range []string{"--project infra-project", "--region us-central1"} {
					if !strings.Contains(err.Error(), context) {
						t.Fatal("missing regional context")
					}
				}
				if lookupError && (!strings.Contains(err.Error(), "list --mine --entitlement") || strings.Contains(err.Error(), "pam status")) {
					t.Fatal("unknown grant ID must lead to listing")
				}
				if !lookupError && !strings.Contains(err.Error(), prefix+" request ") {
					t.Fatal("missing separate request hint")
				}
				if standalone && strings.Contains(err.Error(), "osd ops pam") {
					t.Fatal("standalone hint names wrong binary")
				}
			})
		}
	}
}

func TestGeckoMisregisteredInheritedFlagsFailBeforeClients(t *testing.T) {
	for _, name := range []string{"project", "region", "output"} {
		for _, wrongType := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrong-type=%v", name, wrongType), func(t *testing.T) {
				cmd := newGeckoCmd(false, geckoDeps{})
				for key, value := range map[string]string{"project": "infra-project", "region": "us-central1", "output": "json"} {
					if key == name {
						if wrongType {
							cmd.Flags().Int(key, 0, "")
						}
						continue
					}
					cmd.Flags().String(key, value, "")
				}
				out := new(bytes.Buffer)
				cmd.SetOut(out)
				cmd.SetErr(io.Discard)
				cmd.SilenceUsage = true
				cmd.SilenceErrors = true
				err := runGecko(cmd, "rolebindings", "binding", "--project-namespace", "customer")
				if err == nil || !strings.Contains(err.Error(), "cannot read --"+name) || out.Len() != 0 {
					t.Fatalf("missing typed flag diagnostic: %v", err)
				}
			})
		}
	}
}

func TestGeckoCleanupWarningsPreserveOperationOutcome(t *testing.T) {
	for _, failure := range []bool{false, true} {
		for _, closing := range []string{"workflow", "pam", "both"} {
			t.Run(fmt.Sprintf("failed-operation=%v/%s", failure, closing), func(t *testing.T) {
				wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: geckoAck("accepted")}}
				if failure {
					wf.waitErr = context.DeadlineExceeded
				}
				grants := &fakeGeckoGrants{active: []bool{true}}
				if closing != "pam" {
					wf.closeErr = errors.New("PRIVATE workflow close")
				}
				if closing != "workflow" {
					grants.closeErr = errors.New("PRIVATE PAM close")
				}
				cmd, out, stderr, _ := geckoHarness(true, wf, grants)
				err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", "json")
				if (err != nil) != failure || !strings.Contains(stderr.String(), "cleanup failed") || strings.Contains(stderr.String(), "PRIVATE") || wf.closes != 1 || grants.closes != 1 || wf.calls != 1 {
					t.Fatalf("cleanup altered result: %v", err)
				}
				if failure && (out.Len() != 0 || !strings.Contains(err.Error(), testGeckoExecution)) {
					t.Fatal("lost original error/reference")
				}
				if !failure && out.Len() == 0 {
					t.Fatal("lost successful acknowledgement")
				}
			})
		}
	}
}

type cleanupWarningFailWriter struct{ calls int }

func (w *cleanupWarningFailWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}
func TestGeckoCleanupWarningWriterFailure(t *testing.T) {
	for _, operationFailed := range []bool{false, true} {
		wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: geckoAck("accepted")}, closeErr: errors.New("PRIVATE cleanup")}
		if operationFailed {
			wf.waitErr = context.DeadlineExceeded
		}
		cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
		cmd.SetErr(&cleanupWarningFailWriter{})
		err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", "json")
		if err == nil || !strings.Contains(err.Error(), testGeckoExecution) || strings.Contains(err.Error(), "PRIVATE") || wf.calls != 1 {
			t.Fatalf("unsafe cleanup output failure: %v", err)
		}
		if operationFailed && !strings.Contains(err.Error(), "could not verify completion") {
			t.Fatal("original operation error was replaced")
		}
		if !operationFailed && (out.Len() == 0 || !strings.Contains(err.Error(), "operation outcome unchanged")) {
			t.Fatal("acknowledgement must not become a deletion-failed claim")
		}
	}
}

func TestGeckoForcedDeletionAcceptsLegacyAndNormalAcknowledgements(t *testing.T) {
	for _, withNullNote := range []bool{false, true} {
		data := geckoAck("accepted")
		if withNullNote {
			data["note"] = nil
		}
		wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
		cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
		if err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "--force", "-o", "json"); err != nil || out.Len() == 0 || wf.calls != 1 {
			t.Fatalf("ordinary/legacy acknowledgement rejected: %v", err)
		}
	}
}
