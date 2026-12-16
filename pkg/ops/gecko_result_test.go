package ops

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"sigs.k8s.io/yaml"
)

func TestGeckoResultRejectsMalformedBeforeFormatting(t *testing.T) {
	cases := []struct {
		name     string
		deleting bool
		named    bool
		mutate   func(map[string]interface{})
	}{
		{"wrong status", true, true, func(m map[string]interface{}) { m["status"] = "error" }},
		{"missing status", true, true, func(m map[string]interface{}) { delete(m, "status") }},
		{"wrong resource", true, true, func(m map[string]interface{}) { m["resource_type"] = "roles" }},
		{"wrong namespace", true, true, func(m map[string]interface{}) { m["project_namespace"] = "other" }},
		{"wrong name", true, true, func(m map[string]interface{}) { m["name"] = "other" }},
		{"operation", true, true, func(m map[string]interface{}) { m["operation"] = "delete" }},
		{"unknown deletion", true, true, func(m map[string]interface{}) { m["deletion_state"] = "deleted" }},
		{"null deletion", true, true, func(m map[string]interface{}) { m["deletion_state"] = nil }},
		{"raw", true, true, func(m map[string]interface{}) { m["raw"] = "private" }},
		{"named target mismatch", false, true, func(m map[string]interface{}) {
			m["resource"].(map[string]interface{})["metadata"].(map[string]interface{})["name"] = "other"
		}},
		{"named missing resource", false, true, func(m map[string]interface{}) { delete(m, "resource") }},
		{"unapproved field", false, true, func(m map[string]interface{}) { m["resource"].(map[string]interface{})["secret"] = "private" }},
		{"unapproved metadata", false, true, func(m map[string]interface{}) {
			m["resource"].(map[string]interface{})["metadata"].(map[string]interface{})["uid"] = "private"
		}},
		{"unapproved condition", false, true, func(m map[string]interface{}) {
			m["resource"].(map[string]interface{})["spec"].(map[string]interface{})["condition"] = "private"
		}},
		{"empty subject", false, true, func(m map[string]interface{}) {
			m["resource"].(map[string]interface{})["spec"].(map[string]interface{})["subject"] = ""
		}},
		{"wrong roleRef", false, true, func(m map[string]interface{}) {
			m["resource"].(map[string]interface{})["spec"].(map[string]interface{})["roleRef"] = nil
		}},
		{"wrong API", false, true, func(m map[string]interface{}) { m["resource"].(map[string]interface{})["apiVersion"] = "v1" }},
		{"wrong kind", false, true, func(m map[string]interface{}) { m["resource"].(map[string]interface{})["kind"] = "Role" }},
		{"list over cap", false, false, func(m map[string]interface{}) {
			p := geckoRead("", 21, false)
			for k, v := range p {
				m[k] = v
			}
		}},
		{"list total not returned count", false, false, func(m map[string]interface{}) { m["count"] = 100.0 }},
		{"list fractional count", false, false, func(m map[string]interface{}) { m["count"] = 1.5 }},
		{"list string count", false, false, func(m map[string]interface{}) { m["count"] = "1" }},
		{"list null items", false, false, func(m map[string]interface{}) { m["items"] = nil }},
		{"list malformed item", false, false, func(m map[string]interface{}) { m["items"] = []interface{}{nil} }},
		{"list missing note", false, false, func(m map[string]interface{}) { delete(m, "note") }},
		{"list raw note", false, false, func(m map[string]interface{}) { m["note"] = "private connector body" }},
		{"list invalid note type", false, false, func(m map[string]interface{}) { m["note"] = true }},
		{"list wrong namespace", false, false, func(m map[string]interface{}) {
			m["items"].([]interface{})[0].(map[string]interface{})["metadata"].(map[string]interface{})["namespace"] = "other"
		}},
		{"list pagination token", false, false, func(m map[string]interface{}) { m["continue"] = "private token" }},
		{"list duplicate", false, false, func(m map[string]interface{}) {
			m["items"] = []interface{}{geckoObject("same"), geckoObject("same")}
			m["count"] = 2.0
		}},
	}
	for _, format := range []string{"text", "json", "yaml"} {
		for _, tc := range cases {
			t.Run(format+"/"+tc.name, func(t *testing.T) {
				name := ""
				if tc.named {
					name = "service-admin-rb"
				}
				data := geckoRead(name, 1, false)
				if tc.deleting {
					data = geckoAck("accepted")
				}
				tc.mutate(data)
				execution := testGeckoExecution
				if !tc.deleting {
					execution = strings.Replace(execution, "gecko-delete", "gecko-get", 1)
				}
				wf := &fakeGeckoWorkflow{execution: execution, result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
				cmd, out, _, _ := geckoHarness(tc.deleting, wf, &fakeGeckoGrants{active: []bool{true}})
				args := []string{"rolebindings"}
				if name != "" {
					args = append(args, name)
				}
				args = append(args, "--project-namespace", "kube-customer", "-o", format)
				if err := runGecko(cmd, args...); err == nil || out.Len() != 0 {
					t.Fatalf("err=%v out=%q", err, out.String())
				}
			})
		}
	}
}
func TestGeckoFailurePayload(t *testing.T) {
	request := map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"}
	for _, code := range []string{"invalid_argument", "permission_denied", "not_found", "conflict", "unavailable", "outcome_unknown", "internal", "force_required"} {
		for _, payload := range []string{fmt.Sprintf(`{"code":%q}`, code), fmt.Sprintf(`{"code":%q,"resource_type":"rolebindings","project_namespace":"kube-customer","name":"binding"}`, code)} {
			if got := geckoFailureCode(payload, request); got != code {
				t.Fatalf("%s => %s", payload, got)
			}
		}
	}
	invalid := []string{"", `{"code":"other"}`, `{"code":null}`, `{"code":1}`, `{"code":"not_found","message":"private"}`, `{"code":"not_found","name":"other"}`, `{"code":"not_found","project_namespace":"other"}`, `{"code":"not_found","resource_type":"roles"}`, `{"code":"not_found","code":"internal"}`, `{"code":"not_found"} {}`, `{"code":"not_found"} trailing`, `["not_found"]`, strings.Repeat(" ", 4097) + `{"code":"not_found"}`, string([]byte{'{', '"', 0xff, '"', ':', '"', 'x', '"', '}'})}
	for _, payload := range invalid {
		if got := geckoFailureCode(payload, request); got != "unverified_error" {
			t.Fatalf("unsafe %q => %s", payload, got)
		}
	}
	delete(request, "name")
	if geckoFailureCode(`{"code":"not_found","name":"binding"}`, request) != "unverified_error" {
		t.Fatal("LIST must reject a named error")
	}
}
func TestGeckoReadHasNoPAMOrNativeFlags(t *testing.T) {
	get := newGeckoGetCmd()
	del := newGeckoDeleteCmd()
	for _, name := range []string{"pam-entitlement", "reason", "pam-duration", "namespace", "selector", "all", "force", "grace-period", "limit", "continue"} {
		if get.Flags().Lookup(name) != nil {
			t.Fatalf("read exposes %s", name)
		}
	}
	for _, name := range []string{"reason", "pam-duration", "namespace", "selector", "all", "grace-period"} {
		if del.Flags().Lookup(name) != nil {
			t.Fatalf("delete exposes %s", name)
		}
	}
}

func TestGeckoCreationTimestampCompatibilityAndValidation(t *testing.T) {
	cases := []struct {
		name           string
		value          interface{}
		present, valid bool
	}{
		{name: "older revision without timestamp", valid: true},
		{name: "RFC3339", value: "2026-12-09T10:11:12Z", present: true, valid: true},
		{name: "fractional seconds", value: "2026-12-09T10:11:12.123456789Z", present: true, valid: true},
		{name: "timezone offset", value: "2026-12-09T10:11:12+01:00", present: true, valid: true},
		{name: "null", present: true},
		{name: "empty", value: "", present: true},
		{name: "zero", value: "0001-01-01T00:00:00Z", present: true},
		{name: "invalid date", value: "2026-02-30T10:11:12Z", present: true},
		{name: "missing timezone", value: "2026-12-09T10:11:12", present: true},
		{name: "not timestamp", value: "private untrusted text", present: true},
		{name: "number", value: 123.0, present: true},
		{name: "object", value: map[string]interface{}{"secret": "private"}, present: true},
	}
	for _, named := range []bool{false, true} {
		for _, format := range []string{"text", "json", "yaml"} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("named=%v/%s/%s", named, format, tc.name), func(t *testing.T) {
					name := ""
					if named {
						name = "service-admin-rb"
					}
					data := geckoRead(name, 1, false)
					var object map[string]interface{}
					if named {
						object = data["resource"].(map[string]interface{})
					} else {
						object = data["items"].([]interface{})[0].(map[string]interface{})
					}
					metadata := object["metadata"].(map[string]interface{})
					if tc.present {
						metadata["creationTimestamp"] = tc.value
					} else {
						delete(metadata, "creationTimestamp")
					}
					wf := &fakeGeckoWorkflow{execution: strings.Replace(testGeckoExecution, "gecko-delete", "gecko-get", 1), result: &workflows.ExecutionResult{State: "SUCCEEDED", Result: data}}
					cmd, out, stderr, _ := geckoHarness(false, wf, &fakeGeckoGrants{})
					args := []string{"rolebindings"}
					if named {
						args = append(args, name)
					}
					args = append(args, "--project-namespace", "kube-customer", "-o", format)
					err := runGecko(cmd, args...)
					if (err == nil) != tc.valid {
						t.Fatalf("valid=%v err=%v", tc.valid, err)
					}
					if !tc.valid {
						if out.Len() != 0 {
							t.Fatalf("invalid timestamp printed output: %q", out.String())
						}
						if strings.Contains(err.Error()+stderr.String(), "private") {
							t.Fatal("untrusted timestamp leaked in diagnostic")
						}
						return
					}
					if format == "text" {
						if !strings.Contains(out.String(), "AGE") {
							t.Fatal("missing AGE column")
						}
						if strings.Contains(out.String(), "<unknown>") == tc.present {
							t.Fatalf("unexpected age: %q", out.String())
						}
					} else {
						encoded := out.Bytes()
						if format == "yaml" {
							var convertErr error
							encoded, convertErr = yaml.YAMLToJSON(encoded)
							if convertErr != nil {
								t.Fatal(convertErr)
							}
						}
						var decoded map[string]interface{}
						if err := json.Unmarshal(encoded, &decoded); err != nil {
							t.Fatal(err)
						}
						var gotObject map[string]interface{}
						if named {
							gotObject = decoded["resource"].(map[string]interface{})
						} else {
							gotObject = decoded["items"].([]interface{})[0].(map[string]interface{})
						}
						got, present := gotObject["metadata"].(map[string]interface{})["creationTimestamp"]
						if present != tc.present || (present && got != tc.value) {
							t.Fatalf("timestamp not preserved: %v", got)
						}
					}
					if wf.calls != 1 || wf.waits != 1 {
						t.Fatal("unexpected workflow calls")
					}
				})
			}
		}
	}
}

func TestGeckoForceRequiredMessageContract(t *testing.T) {
	request := map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"}
	message := fmt.Sprintf("%q", geckoForceRequiredMessage)
	for _, tc := range []struct {
		name, payload string
		valid         bool
	}{
		{"legacy", `{"code":"force_required"}`, true},
		{"fixed", `{"code":"force_required","message":` + message + `}`, true},
		{"message first", `{"message":` + message + `,"code":"force_required"}`, true},
		{"matching target", `{"code":"force_required","message":` + message + `,"resource_type":"rolebindings","project_namespace":"kube-customer","name":"binding"}`, true},
		{"arbitrary", `{"code":"force_required","message":"private connector context"}`, false},
		{"altered", `{"code":"force_required","message":` + fmt.Sprintf("%q", geckoForceRequiredMessage+" ") + `}`, false},
		{"wrong code", `{"code":"not_found","message":` + message + `}`, false},
		{"missing code", `{"message":` + message + `}`, false},
		{"null", `{"code":"force_required","message":null}`, false},
		{"number", `{"code":"force_required","message":1}`, false},
		{"object", `{"code":"force_required","message":{}}`, false},
		{"duplicate", `{"code":"force_required","message":` + message + `,"message":` + message + `}`, false},
		{"unknown field", `{"code":"force_required","message":` + message + `,"detail":"private"}`, false},
		{"wrong target", `{"code":"force_required","message":` + message + `,"name":"other"}`, false},
		{"trailing", `{"code":"force_required","message":` + message + `} {}`, false},
		{"oversized", strings.Repeat(" ", 4097) + `{"code":"force_required","message":` + message + `}`, false},
		{"invalid utf8", `{"code":"force_required","message":` + message + `}` + string([]byte{0xff}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "unverified_error"
			if tc.valid {
				want = "force_required"
			}
			if got := geckoFailureCode(tc.payload, request); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}
