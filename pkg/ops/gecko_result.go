package ops

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

// This exact optional workflow message is accepted only for force_required.
// Diagnostics remain code-driven; never display the payload message itself.
const geckoForceRequiredMessage = "This workflow is on a follower. Run the delete on the replication leader for a replicated deletion, or retry here with force: true to delete only locally; replication may recreate the RoleBinding."

// Decode only the agreed logical error object, never execution Context/stacks.
// Reject duplicate keys and trailing JSON as well as unrecognized fields/codes.
func geckoFailureCode(payload string, request map[string]interface{}) string {
	const fallback = "unverified_error"
	if len(payload) == 0 || len(payload) > 4096 || !utf8.ValidString(payload) {
		return fallback
	}
	d := json.NewDecoder(strings.NewReader(payload))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return fallback
	}
	seen := map[string]bool{}
	code := ""
	message := ""
	for d.More() {
		tok, err = d.Token()
		if err != nil {
			return fallback
		}
		key, ok := tok.(string)
		if !ok || seen[key] {
			return fallback
		}
		seen[key] = true
		var value string
		if d.Decode(&value) != nil {
			return fallback
		}
		if key == "code" {
			code = value
			continue
		}
		if key == "message" {
			message = value
			continue
		}
		if key != "resource_type" && key != "project_namespace" && key != "name" {
			return fallback
		}
		if value != request[key] {
			return fallback
		}
	}
	if tok, err = d.Token(); err != nil || tok != json.Delim('}') {
		return fallback
	}
	var trailing interface{}
	if d.Decode(&trailing) != io.EOF {
		return fallback
	}
	if seen["message"] && (code != "force_required" || message != geckoForceRequiredMessage) {
		return fallback
	}
	switch code {
	case "invalid_argument", "permission_denied", "not_found", "conflict", "unavailable", "outcome_unknown", "internal", "force_required":
		return code
	}
	return fallback
}
func exactGeckoKeys(data map[string]interface{}, keys ...string) bool {
	if len(data) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := data[key]; !ok {
			return false
		}
	}
	return true
}
func validateGeckoResult(data map[string]interface{}, namespace, name string, deleting, force bool) error {
	invalid := fmt.Errorf("invalid Gecko result")
	if data == nil || data["status"] != "success" || data["resource_type"] != "rolebindings" || data["project_namespace"] != namespace {
		return invalid
	}
	if deleting {
		// New workflows include a null or fixed follower-risk note. Accept the
		// earlier five-field acknowledgement too; never print arbitrary prose.
		if note, present := data["note"]; present {
			if !exactGeckoKeys(data, "status", "resource_type", "project_namespace", "name", "deletion_state", "note") || (note != nil && note != geckoFollowerDeleteNote) {
				return invalid
			}
			if note == geckoFollowerDeleteNote && !force {
				return invalid
			}
		} else if !exactGeckoKeys(data, "status", "resource_type", "project_namespace", "name", "deletion_state") {
			return invalid
		}
		if data["name"] != name || (data["deletion_state"] != "accepted" && data["deletion_state"] != "pending") {
			return invalid
		}
		return nil
	}
	if name != "" {
		if !exactGeckoKeys(data, "status", "resource_type", "project_namespace", "name", "resource") || data["name"] != name {
			return invalid
		}
		return validateGeckoResource(data["resource"], namespace, name)
	}
	if !exactGeckoKeys(data, "status", "resource_type", "project_namespace", "items", "count", "note") {
		return invalid
	}
	items, ok := data["items"].([]interface{})
	if !ok || len(items) > 20 {
		return invalid
	}
	// Cloud Workflows JSON decoding uses float64. Accept an actual integer for
	// local typed fixtures too, never a string, fractional or total count.
	switch count := data["count"].(type) {
	case float64:
		if count != float64(len(items)) {
			return invalid
		}
	case int:
		if count != len(items) {
			return invalid
		}
	default:
		return invalid
	}
	if data["note"] != nil && data["note"] != geckoListNote {
		return invalid
	}
	seen := map[string]bool{}
	for _, item := range items {
		if err := validateGeckoResource(item, namespace, ""); err != nil {
			return err
		}
		object := item.(map[string]interface{})
		metadata := object["metadata"].(map[string]interface{})
		n := metadata["name"].(string)
		if seen[n] {
			return invalid
		}
		seen[n] = true
	}
	return nil
}

// Shared projection: identity, optional creation timestamp, subject and role reference.
// Retained-data exposure (G2) remains an enablement gate. Unknown fields fail
// closed instead of expanding disclosure when the workflow contract changes.
func validateGeckoResource(value interface{}, namespace, name string) error {
	invalid := fmt.Errorf("unapproved or invalid Gecko resource")
	object, ok := value.(map[string]interface{})
	if !ok || !exactGeckoKeys(object, "apiVersion", "kind", "metadata", "spec") {
		return invalid
	}
	if object["apiVersion"] != "gcp.managed.openshift.io/v1" || object["kind"] != "RoleBinding" {
		return invalid
	}
	metadata, ok := object["metadata"].(map[string]interface{})
	if !ok {
		return invalid
	}
	// Newer workflows include creationTimestamp. Keep earlier read revisions
	// usable without widening the allow-list to unrelated metadata fields.
	if rawTimestamp, present := metadata["creationTimestamp"]; present {
		if !exactGeckoKeys(metadata, "name", "namespace", "creationTimestamp") {
			return invalid
		}
		timestamp, ok := rawTimestamp.(string)
		if !ok {
			return invalid
		}
		created, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil || created.IsZero() {
			return invalid
		}
	} else if !exactGeckoKeys(metadata, "name", "namespace") {
		return invalid
	}
	n, ok := metadata["name"].(string)
	if !ok || !geckoSegment(n) || metadata["namespace"] != namespace || (name != "" && n != name) {
		return invalid
	}
	spec, ok := object["spec"].(map[string]interface{})
	if !ok || !exactGeckoKeys(spec, "subject", "roleRef") {
		return invalid
	}
	subject, ok := spec["subject"].(string)
	if !ok || subject == "" {
		return invalid
	}
	role, ok := spec["roleRef"].(map[string]interface{})
	if !ok || !exactGeckoKeys(role, "kind", "name", "apiGroup") {
		return invalid
	}
	for _, key := range []string{"kind", "name", "apiGroup"} {
		if _, ok := role[key].(string); !ok {
			return invalid
		}
	}

	return nil
}
