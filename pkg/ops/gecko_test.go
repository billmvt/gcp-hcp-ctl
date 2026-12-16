package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

const testGeckoExecution = "projects/infra-project/locations/us-central1/workflows/gecko-delete/executions/real-id"

type fakeGeckoWorkflow struct {
	calls, waits        int
	workflow            string
	request             map[string]interface{}
	result              *workflows.ExecutionResult
	executeErr, waitErr error
	execution           string
	closeErr            error
	closes              int
}

func (f *fakeGeckoWorkflow) Execute(_ context.Context, w string, r map[string]interface{}) (string, error) {
	f.calls++
	f.workflow = w
	f.request = r
	return f.execution, f.executeErr
}
func (f *fakeGeckoWorkflow) WaitForCompletion(context.Context, string) (*workflows.ExecutionResult, error) {
	f.waits++
	return f.result, f.waitErr
}
func (f *fakeGeckoWorkflow) Close() error { f.closes++; return f.closeErr }

type fakeGeckoGrants struct {
	choices  []string
	active   []bool
	errs     []error
	times    []time.Time
	closeErr error
	closes   int
}

func (f *fakeGeckoGrants) HasActiveOwnGrant(_ context.Context, e string, now func() time.Time) (bool, error) {
	i := len(f.choices)
	f.choices = append(f.choices, e)
	f.times = append(f.times, now())
	if i < len(f.errs) && f.errs[i] != nil {
		return false, f.errs[i]
	}
	return i < len(f.active) && f.active[i], nil
}
func (f *fakeGeckoGrants) Close() error { f.closes++; return f.closeErr }
func geckoAck(state string) map[string]interface{} {
	return map[string]interface{}{"status": "success", "resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "service-admin-rb", "deletion_state": state}
}
func geckoObject(name string) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": "gcp.managed.openshift.io/v1", "kind": "RoleBinding",
		"metadata": map[string]interface{}{"name": name, "namespace": "kube-customer", "creationTimestamp": "2026-12-09T10:11:12Z"},
		"spec":     map[string]interface{}{"subject": "synthetic@example.test", "roleRef": map[string]interface{}{"kind": "PlatformRole", "name": "cluster-viewer", "apiGroup": "gcp.managed.openshift.io"}},
	}
}
func geckoRead(name string, count int, truncated bool) map[string]interface{} {
	m := map[string]interface{}{"status": "success", "resource_type": "rolebindings", "project_namespace": "kube-customer"}
	if name != "" {
		m["name"] = name
		m["resource"] = geckoObject(name)
		return m
	}
	items := []interface{}{}
	for i := 0; i < count; i++ {
		items = append(items, geckoObject(fmt.Sprintf("binding-%d", i)))
	}
	m["items"] = items
	m["count"] = float64(count)
	m["note"] = nil
	if truncated {
		m["note"] = geckoListNote
	}
	return m
}
func geckoHarness(deleting bool, w *fakeGeckoWorkflow, g *fakeGeckoGrants) (*cobra.Command, *bytes.Buffer, *bytes.Buffer, *int) {
	factories := new(int)
	now := time.Unix(1000, 123)
	deps := geckoDeps{workflow: func(context.Context, string, string) (geckoWorkflow, error) { *factories++; return w, nil }, grants: func(context.Context, string) (geckoGrantReader, error) { *factories++; return g, nil }, now: func() time.Time { return now }}
	cmd := newGeckoCmd(deleting, deps)
	cmd.Flags().String("project", "infra-project", "")
	cmd.Flags().String("region", "us-central1", "")
	cmd.Flags().StringP("output", "o", "text", "")
	out, stderr := new(bytes.Buffer), new(bytes.Buffer)
	cmd.SetOut(out)
	cmd.SetErr(stderr)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetIn(panicGeckoReader{})
	return cmd, out, stderr, factories
}

type panicGeckoReader struct{}

func (panicGeckoReader) Read([]byte) (int, error)       { panic("Gecko commands must not read stdin") }
func runGecko(cmd *cobra.Command, args ...string) error { cmd.SetArgs(args); return cmd.Execute() }

func TestGeckoValidationBeforeClients(t *testing.T) {
	cases := [][]string{
		{}, {"roles", "x"}, {"rb", "x"}, {"rolebindings", "x", "extra"}, {"rolebindings", ""}, {"rolebindings", ".."}, {"rolebindings", "a/b"}, {"rolebindings", "a%2fb"}, {"rolebindings", "x\nsecret"},
		{"rolebindings", "--project-namespace", ""}, {"rolebindings", "--project-namespace", " "}, {"rolebindings", "--project-namespace", "\t"}, {"rolebindings", "--project-namespace", "a/b"},
		{"rolebindings", "x", "--project-namespace", ""}, {"rolebindings", "x", "--project-namespace", " "}, {"rolebindings", "x", "--project-namespace", "a?b"},
		{"rolebindings", "x", "--project-namespace", "valid", "--timeout", "0s"}, {"rolebindings", "x", "--project-namespace", "valid", "--timeout", "-1s"},
		{"rolebindings", "x", "--project-namespace", "valid", "-o", "xml"}, {"rolebindings", "x", "--project-namespace", "valid", "-n", "native"},
		{"rolebindings", "x", "--project-namespace", "valid", "--all"}, {"rolebindings", "x", "--project-namespace", "valid", "--selector", "x=y"},
		{"rolebindings", "x", "--project-namespace", "valid", "--force=maybe"}, {"rolebindings", "x", "--project-namespace", "valid", "--reason", "incident"},
	}
	for _, deleting := range []bool{false, true} {
		for i, args := range cases {
			t.Run(fmt.Sprintf("delete=%v/%d", deleting, i), func(t *testing.T) {
				cmd, out, _, calls := geckoHarness(deleting, &fakeGeckoWorkflow{}, &fakeGeckoGrants{})
				if err := runGecko(cmd, args...); err == nil {
					t.Fatal("wanted validation failure")
				}
				if *calls != 0 || out.Len() != 0 {
					t.Fatalf("cloud initialization/output before validation: %d %q", *calls, out.String())
				}
			})
		}
	}
	for _, name := range []string{"", "service-admin-rb"} {
		for _, namespace := range []string{"", " ", "\t"} {
			args := []string{"rolebindings"}
			if name != "" {
				args = append(args, name)
			}
			if namespace != "" {
				args = append(args, "--project-namespace", namespace)
			}
			cmd, out, _, calls := geckoHarness(false, &fakeGeckoWorkflow{}, &fakeGeckoGrants{})
			if runGecko(cmd, args...) == nil || *calls != 0 || out.Len() != 0 {
				t.Fatal("G3 validation must precede all calls")
			}
		}
	}
}
func TestGeckoRequestsAndAllFormats(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, mode := range []string{"accepted", "pending", "named", "empty", "twenty", "truncated"} {
			t.Run(format+"/"+mode, func(t *testing.T) {
				deleting := mode == "accepted" || mode == "pending"
				name := "service-admin-rb"
				var data map[string]interface{}
				switch mode {
				case "accepted", "pending":
					data = geckoAck(mode)
				case "named":
					data = geckoRead(name, 0, false)
				case "empty":
					name = ""
					data = geckoRead("", 0, false)
				case "twenty":
					name = ""
					data = geckoRead("", 20, false)
				case "truncated":
					name = ""
					data = geckoRead("", 20, true)
				}
				execution := testGeckoExecution
				if !deleting {
					execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
				}
				wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
				grants := &fakeGeckoGrants{active: []bool{true}}
				cmd, out, stderr, calls := geckoHarness(deleting, wf, grants)
				args := []string{"rolebindings"}
				if name != "" {
					args = append(args, name)
				}
				args = append(args, "--project-namespace", "kube-customer", "-o", format)
				if err := runGecko(cmd, args...); err != nil {
					t.Fatal(err)
				}
				want := map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer"}
				if name != "" {
					want["name"] = name
				}
				if !reflect.DeepEqual(wf.request, want) || wf.calls != 1 || wf.waits != 1 {
					t.Fatalf("request/calls: %+v %+v", wf, want)
				}
				if out.Len() == 0 || !strings.Contains(stderr.String(), execution) {
					t.Fatal("missing output/reference")
				}
				if format != "text" {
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
						t.Fatalf("invalid machine stdout: %v", err)
					}
					if !reflect.DeepEqual(decoded, data) {
						t.Fatalf("projection changed: got %#v want %#v", decoded, data)
					}
				}
				if mode == "truncated" && !strings.Contains(out.String(), geckoListNote) {
					t.Fatal("note not visible")
				}
				if !deleting && (len(grants.choices) != 0 || *calls != 1 || wf.workflow != "gecko-get") {
					t.Fatal("read must not call PAM/metadata/mutation")
				}
				if deleting && strings.Contains(out.String(), "deleted") {
					t.Fatal("must not claim disappearance")
				}
			})
		}
	}
}
func TestGeckoFailuresAreSafeBeforeOutput(t *testing.T) {
	secret := "secret-token connector-stack synthetic@example.test"
	cases := []struct {
		name                string
		result              *workflows.ExecutionResult
		executeErr, waitErr error
		execution           string
	}{
		{name: "nil"}, {name: "failed", result: &workflows.ExecutionResult{State: "FAILED", Error: secret, ErrorPayload: `{"code":"not_found"}`}},
		{name: "cancelled", result: &workflows.ExecutionResult{State: "CANCELLED", Error: secret}},
		{name: "active", result: &workflows.ExecutionResult{State: "ACTIVE"}},
		{name: "raw", result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: map[string]interface{}{"raw": secret}}},
		{name: "nil payload", result: &workflows.ExecutionResult{State: "SUCCEEDED"}},
		{name: "transport", executeErr: errors.New(secret)},
		{name: "known submission error", executeErr: errors.New(secret), execution: testGeckoExecution},
		{name: "wait timeout", waitErr: context.DeadlineExceeded},
		{name: "wait cancelled", waitErr: context.Canceled},
		{name: "wait denied", waitErr: errors.New(secret)},
	}
	for _, deleting := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("delete=%v/%s/%s", deleting, format, tc.name), func(t *testing.T) {
					execution := tc.execution
					if execution == "" && tc.executeErr == nil {
						execution = testGeckoExecution
					}
					if !deleting {
						execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
					}
					wf := &fakeGeckoWorkflow{execution: execution, result: tc.result, executeErr: tc.executeErr, waitErr: tc.waitErr}
					cmd, out, stderr, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
					err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format)
					if err == nil || out.Len() != 0 {
						t.Fatalf("err=%v stdout=%q", err, out.String())
					}
					diagnostic := err.Error() + stderr.String()
					if strings.Contains(diagnostic, secret) || strings.Contains(diagnostic, "secret-token") {
						t.Fatal("unsafe error")
					}
					if execution != "" && !strings.Contains(diagnostic, execution) {
						t.Fatal("lost known execution reference")
					}
					if tc.executeErr != nil && tc.execution == "" && strings.Contains(diagnostic, "execution:") {
						t.Fatal("fabricated execution ID")
					}
					if wf.calls != 1 || wf.waits > 1 {
						t.Fatal("automatic resubmission/polling")
					}
				})
			}
		}
	}
}
func TestGeckoEntitlementSelection(t *testing.T) {
	prefix := "projects/infra-project/locations/global/entitlements/"
	g, p := prefix+geckoEntitlement, prefix+"workflows-invoker"
	cases := []struct {
		name    string
		flag    []string
		active  []bool
		errs    []error
		want    []string
		success bool
		hint    string
	}{
		{name: "default short circuit", active: []bool{true}, want: []string{g}, success: true},
		{name: "default fallback", active: []bool{false, true}, want: []string{g, p}, success: true},
		{name: "default absent", want: []string{g, p}, hint: g},
		{name: "default error", errs: []error{errors.New("private")}, want: []string{g}},
		{name: "fallback error", errs: []error{nil, errors.New("private")}, want: []string{g, p}},
		{name: "explicit default", flag: []string{geckoEntitlement}, want: []string{g}, hint: g},
		{name: "explicit default active", flag: []string{geckoEntitlement}, active: []bool{true}, want: []string{g}, success: true},
		{name: "explicit platform", flag: []string{"workflows-invoker"}, want: []string{p}, hint: p},
		{name: "explicit full", flag: []string{p}, active: []bool{true}, want: []string{p}, success: true},
		{name: "explicit error", flag: []string{geckoEntitlement}, errs: []error{errors.New("private")}, want: []string{g}},
		{name: "empty", flag: []string{""}}, {name: "invalid", flag: []string{"wrong/id"}},
		{name: "cross project", flag: []string{"projects/other/locations/global/entitlements/" + geckoEntitlement}},
		{name: "regional", flag: []string{"projects/infra-project/locations/us-central1/entitlements/" + geckoEntitlement}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grants := &fakeGeckoGrants{active: tc.active, errs: tc.errs}
			wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: geckoAck("accepted")}}
			cmd, out, _, _ := geckoHarness(true, wf, grants)
			args := []string{"rolebindings", "service-admin-rb", "--project-namespace", "kube-customer"}
			if len(tc.flag) > 0 {
				args = append(args, "--pam-entitlement", tc.flag[0])
			}
			err := runGecko(cmd, args...)
			if (err == nil) != tc.success {
				t.Fatalf("err=%v", err)
			}
			if !reflect.DeepEqual(grants.choices, tc.want) {
				t.Fatalf("lookups %v want %v", grants.choices, tc.want)
			}
			for _, now := range grants.times {
				if now != time.Unix(1000, 123) {
					t.Fatal("clock not controlled")
				}
			}
			if !tc.success && (wf.calls != 0 || out.Len() != 0) {
				t.Fatal("must fail before workflow execution")
			}
			if tc.hint != "" {
				if !strings.Contains(err.Error(), "osd ops pam request "+tc.hint) || strings.Contains(err.Error(), "gcphcpctl") {
					t.Fatal("missing current-binary separate selected request hint")
				}
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("raw PAM error exposed")
			}
		})
	}
}

type failGeckoWriter struct{}

func (failGeckoWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func TestGeckoWriterFailures(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			for _, stderr := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v/%s/stderr=%v", deleting, format, stderr), func(t *testing.T) {
					data := geckoRead("", 0, false)
					execution := strings.Replace(testGeckoExecution, "gecko-delete", "gecko-get", 1)
					args := []string{"rolebindings"}
					if deleting {
						data = geckoAck("pending")
						execution = testGeckoExecution
						args = append(args, "service-admin-rb")
					}
					wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
					cmd, _, _, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
					if stderr {
						cmd.SetErr(failGeckoWriter{})
					} else {
						cmd.SetOut(failGeckoWriter{})
					}
					args = append(args, "--project-namespace", "kube-customer", "-o", format)
					if err := runGecko(cmd, args...); err == nil || !strings.Contains(err.Error(), execution) {
						t.Fatalf("writer failure/reference: %v", err)
					}
					if wf.calls != 1 {
						t.Fatal("must not resubmit on output error")
					}
				})
			}
		}
	}
}

func TestGeckoSharedPathSafetyAndUnchangedRequests(t *testing.T) {
	// Shared local structural-safety fixtures, NOT claims of API acceptance.
	accepted := []string{"ordinary-name", "service-admin-rb", "kube-customer", "gke-customer", "gmp-customer", "Upper_CASE.dot:~", "binding@+=", "é-binding", "项目-1"}
	rejected := []string{"", ".", "..", " lead", "trail ", "in side", "in\u00a0side", "\u2003", "c0\x00", "c1\u0085", "del\x7f", "a/b", `a\b`, "a%b", "a?b", "a#b", "%2e%2e", "a%2Fb", string([]byte{0xff})}
	for _, s := range rejected {
		if geckoSegment(s) {
			t.Errorf("unsafe segment accepted: %q", s)
		}
	}
	for _, s := range accepted {
		for _, deleting := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/%s", deleting, s), func(t *testing.T) {
				if !geckoSegment(s) {
					t.Fatal("safe structural fixture rejected")
				}
				data := geckoAck("accepted")
				execution := testGeckoExecution
				if !deleting {
					data = geckoRead(s, 0, false)
					execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
					data["resource"].(map[string]interface{})["metadata"].(map[string]interface{})["namespace"] = s
				}
				data["project_namespace"] = s
				data["name"] = s
				wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
				cmd, _, _, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
				if err := runGecko(cmd, "rolebindings", s, "--project-namespace", s, "-o", "json"); err != nil {
					t.Fatal(err)
				}
				if wf.request["project_namespace"] != s || wf.request["name"] != s {
					t.Fatal("must not trim, normalize, encode or rewrite workflow JSON")
				}
			})
		}
	}
}

// This guards structural routing safety and identity preservation, not API
// acceptance of either Unicode spelling. Without an API canonical-form rule,
// composing a decomposed name could select a different stored deletion target.
func TestGeckoPreservesDecomposedUnicodeIdentity(t *testing.T) {
	const composed = "\u00e9-binding"
	const decomposed = "e\u0301-binding"
	const namespace = "e\u0301-customer"
	for _, mode := range []string{"get", "list", "delete"} {
		t.Run(mode, func(t *testing.T) {
			data := geckoRead(decomposed, 0, false)
			if mode == "list" {
				data = geckoRead("", 0, false)
				data["items"] = []interface{}{geckoObject(composed), geckoObject(decomposed)}
				data["count"] = float64(2)
			} else if mode == "delete" {
				data = geckoAck("accepted")
				data["name"] = decomposed
			}
			data["project_namespace"] = namespace
			if mode == "get" {
				data["resource"].(map[string]interface{})["metadata"].(map[string]interface{})["namespace"] = namespace
			} else if mode == "list" {
				for _, item := range data["items"].([]interface{}) {
					item.(map[string]interface{})["metadata"].(map[string]interface{})["namespace"] = namespace
				}
			}
			execution := testGeckoExecution
			if mode != "delete" {
				execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
			}
			wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
			cmd, out, _, _ := geckoHarness(mode == "delete", wf, &fakeGeckoGrants{active: []bool{true}})
			args := []string{"rolebindings"}
			if mode != "list" {
				args = append(args, decomposed)
			}
			args = append(args, "--project-namespace", namespace, "-o", "json")
			if err := runGecko(cmd, args...); err != nil {
				t.Fatal(err)
			}
			if got := wf.request["project_namespace"]; got != namespace {
				t.Fatalf("namespace rewritten: got %q, want original %q", got, namespace)
			}
			if mode != "list" {
				if got := wf.request["name"]; got != decomposed {
					t.Fatalf("name rewritten: got %q, want original %q (not composed %q)", got, decomposed, composed)
				}
			} else if _, present := wf.request["name"]; present {
				t.Fatal("LIST must omit name")
			}
			var decoded map[string]interface{}
			if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, data) {
				t.Fatal("Unicode identities changed in output; composed and decomposed LIST names must remain distinct")
			}
			if wf.calls != 1 || wf.waits != 1 {
				t.Fatal("unexpected workflow calls")
			}
		})
	}
}

func TestGeckoMissingPAMAndVerificationErrorsEveryMode(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, lookupError := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/error=%v", format, lookupError), func(t *testing.T) {
				grants := &fakeGeckoGrants{}
				if lookupError {
					grants.errs = []error{errors.New("PRIVATE subject and credentials")}
				}
				wf := &fakeGeckoWorkflow{}
				cmd, out, _, _ := geckoHarness(true, wf, grants)
				err := runGecko(cmd, "rolebindings", "binding", "--project-namespace", "customer", "-o", format)
				if err == nil || out.Len() != 0 || wf.calls != 0 || strings.Contains(err.Error(), "PRIVATE") {
					t.Fatalf("%v stdout=%q calls=%d", err, out.String(), wf.calls)
				}
			})
		}
	}
}
func TestGeckoKnownAndUnknownExecutionReferences(t *testing.T) {
	for _, execution := range []string{"", "PRIVATE\nconnector", "projects/other/locations/us-central1/workflows/gecko-delete/executions/wrong-project"} {
		wf := &fakeGeckoWorkflow{execution: execution}
		cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
		if err := runGecko(cmd, "rolebindings", "binding", "--project-namespace", "customer"); err == nil || strings.Contains(err.Error(), "PRIVATE") || out.Len() != 0 || wf.waits != 0 {
			t.Fatalf("invalid reference must not poll/leak: %v", err)
		}
	}
}
func TestGeckoTruncatedShortPagePreservesNote(t *testing.T) {
	// The item cap is not an assertion of completeness or a minimum page size.
	for _, format := range []string{"text", "json", "yaml"} {
		data := geckoRead("", 3, true)
		wf := &fakeGeckoWorkflow{execution: strings.Replace(testGeckoExecution, "gecko-delete", "gecko-get", 1), result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
		cmd, out, _, _ := geckoHarness(false, wf, &fakeGeckoGrants{})
		if err := runGecko(cmd, "rolebindings", "--project-namespace", "kube-customer", "-o", format); err != nil || !strings.Contains(out.String(), geckoListNote) {
			t.Fatalf("%s: %v %q", format, err, out.String())
		}
	}
}

type shortGeckoWriter struct {
	partial   bytes.Buffer
	withError bool
}

func (w *shortGeckoWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n > 3 {
		n = 3
	}
	written, err := w.partial.Write(p[:n])
	if err != nil {
		return written, err
	}
	if w.withError {
		return n, io.ErrClosedPipe
	}
	return n, nil
}
func TestGeckoPartialWriterFailureIsNonzeroWithoutResubmission(t *testing.T) {
	for _, format := range []string{"text", "json", "yaml"} {
		for _, withError := range []bool{false, true} {
			wf := &fakeGeckoWorkflow{execution: testGeckoExecution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: geckoAck("accepted")}}
			cmd, _, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
			writer := &shortGeckoWriter{withError: withError}
			cmd.SetOut(writer)
			if err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format); err == nil || wf.calls != 1 || writer.partial.Len() == 0 {
				t.Fatalf("partial output must still fail: %v", err)
			}
		}
	}
}

func TestGeckoCanonicalNumericProjectExecution(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			t.Run(fmt.Sprintf("delete=%v/%s", deleting, format), func(t *testing.T) {
				execution := strings.Replace(testGeckoExecution, "projects/infra-project/", "projects/104268940915/", 1)
				data := geckoAck("accepted")
				if !deleting {
					execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
					data = geckoRead("service-admin-rb", 0, false)
				}
				wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{Name: execution, State: "SUCCEEDED", Result: data}}
				cmd, out, stderr, _ := geckoHarness(deleting, wf, &fakeGeckoGrants{active: []bool{true}})
				if err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer", "-o", format); err != nil {
					t.Fatal(err)
				}
				if wf.calls != 1 || wf.waits != 1 || out.Len() == 0 || !strings.Contains(stderr.String(), execution) {
					t.Fatal("must preserve and poll canonical execution without resubmission")
				}
			})
		}
	}
}
func TestGeckoExecutionReferenceProjectAndRouteValidation(t *testing.T) {
	canonical := "projects/104268940915/locations/us-central1/workflows/gecko-get/executions/real-id"
	cases := []struct {
		name, project string
		valid         bool
	}{
		{canonical, "infra-project", true},
		{canonical, "104268940915", true},
		{canonical, "999999999999", false},
		{strings.Replace(canonical, "104268940915", "other-project", 1), "infra-project", false},
		{strings.Replace(canonical, "us-central1", "us-east1", 1), "infra-project", false},
		{strings.Replace(canonical, "gecko-get", "gecko-delete", 1), "infra-project", false},
		{canonical + "/extra", "infra-project", false},
		{canonical + "\nprivate", "infra-project", false},
		{strings.Replace(canonical, "104268940915", "0", 1), "infra-project", false},
	}
	for _, tc := range cases {
		if got := geckoExecutionReference(tc.name, tc.project, "us-central1", "gecko-get"); (got != "") != tc.valid {
			t.Errorf("reference=%q project=%q got=%q", tc.name, tc.project, got)
		}
	}
}
func TestGeckoCanonicalReferencePreservedOnTimeout(t *testing.T) {
	execution := strings.Replace(testGeckoExecution, "projects/infra-project/", "projects/104268940915/", 1)
	wf := &fakeGeckoWorkflow{execution: execution, waitErr: context.DeadlineExceeded}
	cmd, out, _, _ := geckoHarness(true, wf, &fakeGeckoGrants{active: []bool{true}})
	err := runGecko(cmd, "rolebindings", "service-admin-rb", "--project-namespace", "kube-customer")
	if err == nil || !strings.Contains(err.Error(), execution) || wf.calls != 1 || wf.waits != 1 || out.Len() != 0 {
		t.Fatalf("lost canonical reference or resubmitted: %v", err)
	}
}
