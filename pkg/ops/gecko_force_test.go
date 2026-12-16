package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"sigs.k8s.io/yaml"
)

func TestGeckoDeleteForceRequestAndAcknowledgement(t *testing.T) {
	cases := []struct {
		name  string
		flags []string
		value bool
	}{
		{name: "omitted"},
		{name: "bare true", flags: []string{"--force"}, value: true},
		{name: "explicit true", flags: []string{"--force=true"}, value: true},
		{name: "explicit false", flags: []string{"--force=false"}},
	}
	for _, format := range []string{"text", "json", "yaml"} {
		for _, state := range []string{"accepted", "pending"} {
			for _, tc := range cases {
				t.Run(format+"/"+state+"/"+tc.name, func(t *testing.T) {
					data := geckoAck(state)
					data["note"] = nil
					if tc.value {
						data["note"] = geckoFollowerDeleteNote
					}
					wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
					grants := &fakeGeckoGrants{active: []bool{true}}
					cmd, out, _, factories := geckoHarness(true, wf, grants)
					args := []string{"rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format}
					if err := runGecko(cmd, append(args, tc.flags...)...); err != nil {
						t.Fatal(err)
					}
					want := map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "service-admin-rb"}
					if len(tc.flags) != 0 {
						want["force"] = tc.value
					}
					if !reflect.DeepEqual(wf.request, want) {
						t.Fatalf("request = %#v, want %#v", wf.request, want)
					}
					if wf.workflow != "gecko-delete" || wf.calls != 1 || wf.waits != 1 || *factories != 2 || len(grants.choices) != 1 {
						t.Fatal("force must retain PAM verification and exactly one workflow execution")
					}
					if format == "text" {
						if strings.Contains(out.String(), geckoFollowerDeleteNote) != tc.value || !strings.Contains(out.String(), "disappearance is not confirmed") {
							t.Fatalf("missing acknowledgement or follower warning: %q", out.String())
						}
					} else {
						encoded := out.Bytes()
						if format == "yaml" {
							var err error
							encoded, err = yaml.YAMLToJSON(encoded)
							if err != nil {
								t.Fatal(err)
							}
						}
						var decoded map[string]interface{}
						if err := json.Unmarshal(encoded, &decoded); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(decoded, data) {
							t.Fatalf("acknowledgement changed: %#v", decoded)
						}
					}
				})
			}
		}
	}
}

func TestGeckoForceCannotBypassValidationOrReadScope(t *testing.T) {
	cases := []struct {
		deleting bool
		args     []string
	}{
		{false, []string{"rolebindings", "--project-namespace", "customer", "--force"}},
		{false, []string{"rolebindings", "binding", "--project-namespace", "customer", "--force=false"}},
		{true, []string{"rolebindings", "binding", "--project-namespace", "customer", "--force=invalid"}},
		{true, []string{"roles", "binding", "--project-namespace", "customer", "--force"}},
		{true, []string{"rolebindings", "binding", "--force"}},
		{true, []string{"rolebindings", "../binding", "--project-namespace", "customer", "--force"}},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			cmd, out, _, factories := geckoHarness(tc.deleting, &fakeGeckoWorkflow{}, &fakeGeckoGrants{})
			if err := runGecko(cmd, tc.args...); err == nil || out.Len() != 0 || *factories != 0 {
				t.Fatalf("invalid forced request reached a client: err=%v factories=%d", err, *factories)
			}
		})
	}
}

func TestGeckoForceCannotBypassPAM(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, lookupError := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lookup-error=%v", format, lookupError), func(t *testing.T) {
				grants := &fakeGeckoGrants{}
				if lookupError {
					grants.errs = []error{errors.New("private PAM error")}
				}
				wf := &fakeGeckoWorkflow{}
				cmd, out, _, factories := geckoHarness(true, wf, grants)
				err := runGecko(cmd, "rolebindings", "binding", "--project-namespace", "customer", "--force", "--pam-entitlement", geckoEntitlement, "-o", format)
				if err == nil || out.Len() != 0 || wf.calls != 0 || *factories != 1 || len(grants.choices) != 1 || strings.Contains(err.Error(), "private") {
					t.Fatalf("force bypassed PAM or leaked details: %v", err)
				}
			})
		}
	}
}

func TestGeckoForceRequiredDoesNotAutomaticallyResubmit(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, tc := range []struct {
			name, payload string
			valid         bool
		}{
			{"legacy", `{"code":"force_required"}`, true},
			{"fixed message", fmt.Sprintf(`{"code":"force_required","message":%q}`, geckoForceRequiredMessage), true},
			{"unsafe message", `{"code":"force_required","message":"private connector context"}`, false},
		} {
			t.Run(format+"/"+tc.name, func(t *testing.T) {
				payload, validPayload := tc.payload, tc.valid
				wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "FAILED", ErrorPayload: payload, Error: "private connector context"}}
				cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
				err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format)
				if err == nil || out.Len() != 0 || wf.calls != 1 || wf.waits != 1 {
					t.Fatalf("refusal must fail once without output: %v", err)
				}
				if strings.Contains(err.Error(), "--force") != validPayload || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), testGeckoExecution) {
					t.Fatalf("unsafe refusal diagnostic: %v", err)
				}
				if _, present := wf.request["force"]; present {
					t.Fatal("must not add force or resubmit after a follower refusal")
				}
			})
		}
	}
}

func TestGeckoDeleteRejectsUnapprovedNoteBeforePrinting(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, note := range []interface{}{true, 123, "private connector context", map[string]interface{}{"token": "private"}} {
			data := geckoAck("accepted")
			data["note"] = note
			wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
			cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
			err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "--force", "-o", format)
			if err == nil || out.Len() != 0 || wf.calls != 1 || strings.Contains(err.Error(), "private") {
				t.Fatalf("unapproved note was accepted or leaked: %v", err)
			}
		}
	}
}

func TestGeckoForcedAmbiguousFailureNeverResubmits(t *testing.T) {
	for _, duringSubmission := range []bool{false, true} {
		t.Run(fmt.Sprintf("submission=%v", duringSubmission), func(t *testing.T) {
			wf := &fakeGeckoWorkflow{execution: testGeckoExecution, waitErr: context.DeadlineExceeded}
			if duringSubmission {
				wf.execution = ""
				wf.executeErr = errors.New("private transport failure")
			}
			cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
			err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "--force", "-o", "json")
			if err == nil || !strings.Contains(err.Error(), "outcome unknown") || strings.Contains(err.Error(), "private") || out.Len() != 0 || wf.calls != 1 || wf.request["force"] != true {
				t.Fatalf("force changed ambiguous-outcome handling or resubmitted: %v", err)
			}
			if duringSubmission {
				if wf.waits != 0 || strings.Contains(err.Error(), "execution:") {
					t.Fatal("must not poll or fabricate a reference after a lost submission response")
				}
			} else if wf.waits != 1 || !strings.Contains(err.Error(), testGeckoExecution) {
				t.Fatal("must preserve the known reference on completion timeout")
			}
		})
	}
}
