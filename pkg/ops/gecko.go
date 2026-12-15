package ops

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pampkg "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/pam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/output"
	"github.com/spf13/cobra"
)

type geckoWorkflow interface {
	Execute(context.Context, string, map[string]interface{}) (string, error)
	WaitForCompletion(context.Context, string) (*workflows.ExecutionResult, error)
	Close() error
}
type geckoGrantReader interface {
	HasActiveOwnGrant(context.Context, string, func() time.Time) (bool, error)
	Close() error
}
type geckoDeps struct {
	workflow func(context.Context, string, string) (geckoWorkflow, error)
	grants   func(context.Context, string) (geckoGrantReader, error)
	now      func() time.Time
}

func defaultGeckoDeps() geckoDeps {
	return geckoDeps{
		workflow: func(ctx context.Context, p, r string) (geckoWorkflow, error) { return workflows.NewClient(ctx, p, r) },
		grants:   func(ctx context.Context, p string) (geckoGrantReader, error) { return pampkg.NewClient(ctx, p) }, now: time.Now,
	}
}

const geckoEntitlement = "gecko-workflows-invoker"
const geckoListNote = "Results are limited to 20 items; more results exist."
const geckoFollowerDeleteNote = "Local follower deletion only; replication may recreate this resource."

var geckoContextID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
var geckoProjectNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
var geckoEntitlementID = regexp.MustCompile(`^[a-z][a-z0-9-]{3,62}$`)

// Validate safe path segments without introducing unverified DNS/project-name
// restrictions. Preserve original UTF-8 unchanged: the workflow encodes each
// accepted component when constructing its fixed route. Exact API-compatible
// syntax/length and Unicode round-trip remain acceptance gates.
func geckoSegment(s string) bool {
	if s == "" || !utf8.ValidString(s) || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`/\\%?#`, r) {
			return false
		}
	}
	return true
}
func resolveGeckoEntitlement(project, value string, explicit bool) (string, error) {
	if !explicit {
		value = geckoEntitlement
	}
	prefix := "projects/" + project + "/locations/global/entitlements/"
	id := strings.TrimPrefix(value, prefix)
	if !geckoEntitlementID.MatchString(id) {
		return "", fmt.Errorf("invalid --pam-entitlement: use an entitlement ID or its global name in --project")
	}
	return prefix + id, nil
}
func newGeckoGetCmd() *cobra.Command    { return newGeckoCmd(false, defaultGeckoDeps()) }
func newGeckoDeleteCmd() *cobra.Command { return newGeckoCmd(true, defaultGeckoDeps()) }

func newGeckoCmd(deleting bool, deps geckoDeps) *cobra.Command {
	var namespace, entitlement string
	var force bool
	var timeout time.Duration
	verb, positional, short := "get", "[name]", "Read Gecko resources via a regional Cloud Workflow"
	if deleting {
		verb, positional, short = "delete", "<name>", "Request named Gecko resource deletion via a regional Cloud Workflow"
	}
	long := `Access supported Gecko resources in an explicit logical customer namespace.
Currently supported resource types: rolebindings.
--project selects the regional infrastructure project, not the logical namespace.
No direct API transport or automatic cross-region fallback is used.`
	if deleting {
		long += `
Replicated resources normally require the configured write/leader region.
--force acknowledges local follower deletion; replication may recreate the resource.
It does not bypass PAM, validation or Kubernetes finalizers. Deletion acknowledges
acceptance or pending deletion, not confirmed disappearance. There is no pre-read
or automatic resubmission. An already active PAM grant must be obtained separately
with ops pam request; this command never requests access, prompts, reads stdin,
or waits for approval.`
	} else {
		long += `
Omit name to LIST one page of at most 20 items; specify a nonempty name for GET.
Truncated results include a visible note. No selectors or pagination are offered.
Reads use standing permissions with no PAM lookup or elevation request and report
observed regional state, not guaranteed globally fresh authorization.`
	}
	cmd := &cobra.Command{
		Use:   "gecko-" + verb + " <resource-type> " + positional,
		Short: short,
		Long:  long,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) < 1 || len(args) > 2 || (deleting && len(args) != 2) {
				return fmt.Errorf("expected rolebindings %s", positional)
			}
			if args[0] != "rolebindings" {
				return fmt.Errorf("only rolebindings is supported")
			}
			if len(args) == 2 && !geckoSegment(args[1]) {
				return fmt.Errorf("invalid RoleBinding name")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if !geckoSegment(namespace) {
				return fmt.Errorf("--project-namespace is required and must be a canonical path segment")
			}
			project, _ := cmd.Flags().GetString("project")
			region, _ := cmd.Flags().GetString("region")
			format, _ := cmd.Flags().GetString("output")
			if !geckoContextID.MatchString(project) || !geckoContextID.MatchString(region) {
				return fmt.Errorf("valid --project and --region are required")
			}
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			if format != "text" && format != "json" && format != "yaml" {
				return fmt.Errorf("--output must be text, json or yaml")
			}
			selected := ""
			explicit := cmd.Flags().Changed("pam-entitlement")
			if deleting {
				var err error
				selected, err = resolveGeckoEntitlement(project, entitlement, explicit)
				if err != nil {
					return err
				}
			}
			request := map[string]interface{}{"resource_type": "rolebindings", "project_namespace": namespace}
			name := ""
			if len(args) == 2 {
				name = args[1]
				request["name"] = name
			}
			// Omit the optional key unless explicitly selected, retaining
			// compatibility with older workflow request contracts.
			if deleting && cmd.Flags().Changed("force") {
				request["force"] = force
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			if deleting {
				reader, err := deps.grants(ctx, project)
				if err != nil {
					return fmt.Errorf("PAM client initialization failed")
				}
				defer reader.Close()
				if err := checkGeckoGrant(ctx, reader, selected, project, region, explicit, deps.now); err != nil {
					return err
				}
			}
			client, err := deps.workflow(ctx, project, region)
			if err != nil {
				return fmt.Errorf("workflow client initialization failed")
			}
			defer client.Close()
			workflow := "gecko-" + verb
			execution, err := client.Execute(ctx, workflow, request)
			reference := geckoExecutionReference(execution, project, region, workflow)
			if err != nil {
				return geckoExecutionError("submission outcome unknown; inspect executions before another explicit attempt", reference)
			}
			if reference == "" {
				return fmt.Errorf("workflow returned no valid execution reference; outcome unknown")
			}
			if _, err := fmt.Fprintf(geckoCheckedWriter{cmd.ErrOrStderr()}, "Execution: %s\n", reference); err != nil {
				return geckoExecutionError("writing execution reference failed; outcome unknown", reference)
			}
			result, err := client.WaitForCompletion(ctx, execution)
			if err != nil {
				return geckoExecutionError("could not verify completion; outcome unknown; local timeout does not cancel the workflow", reference)
			}
			if result == nil {
				return geckoExecutionError("workflow returned no result; outcome unknown", reference)
			}
			if result.Name != "" && result.Name != execution {
				return geckoExecutionError("workflow returned a mismatched execution; outcome unknown", reference)
			}
			if result.State != "SUCCEEDED" {
				code := geckoFailureCode(result.ErrorPayload, request)
				if deleting && code == "force_required" {
					return geckoExecutionError("workflow rejected deletion: force_required; use --force only to acknowledge follower-local deletion and possible recreation", reference)
				}
				return geckoExecutionError("workflow failed: "+code, reference)
			}
			if err := validateGeckoResult(result.Result, namespace, name, deleting); err != nil {
				return geckoExecutionError("invalid workflow result; outcome unknown", reference)
			}
			if err := printGeckoResult(cmd.OutOrStdout(), format, result.Result, deleting); err != nil {
				return geckoExecutionError("writing result failed", reference)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&namespace, "project-namespace", "", "Logical customer project namespace (required)")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "Maximum verification and execution wait (not workflow cancellation)")
	if deleting {
		cmd.Flags().StringVar(&entitlement, "pam-entitlement", "", "Pre-existing grant entitlement; explicit selection disables fallback")
		cmd.Flags().BoolVar(&force, "force", false, "Acknowledge local follower deletion and possible recreation by replication; does not bypass PAM, validation or finalizers")
	}
	return cmd
}
func checkGeckoGrant(ctx context.Context, r geckoGrantReader, selected, project, region string, explicit bool, now func() time.Time) error {
	choices := []string{selected}
	if !explicit {
		choices = append(choices, "projects/"+project+"/locations/global/entitlements/workflows-invoker")
	}
	for _, choice := range choices {
		active, err := r.HasActiveOwnGrant(ctx, choice, now)
		if err != nil {
			return fmt.Errorf("PAM lookup or expiry verification failed; inspect grants with ops pam status before retrying; access was not requested")
		}
		if active {
			return nil
		}
	}
	return fmt.Errorf("no acceptable active PAM grant; request access separately:\n  osd ops pam request %s --project %s --region %s --reason \"incident and intended customer scope\"", selected, project, region)
}

// The authenticated CreateExecution response is authoritative for its resource
// name. Google may canonicalize a requested project ID to its numeric project
// number; do not discard that known reference or require metadata permissions
// just to resolve the alias. Still require the requested region/workflow and a
// safe execution ID. An explicitly numeric requested project must match exactly.
func geckoExecutionReference(name, project, region, workflow string) string {
	parts := strings.Split(name, "/")
	if len(parts) != 8 || parts[0] != "projects" || parts[2] != "locations" || parts[3] != region || parts[4] != "workflows" || parts[5] != workflow || parts[6] != "executions" || !geckoContextID.MatchString(parts[7]) {
		return ""
	}
	if parts[1] != project && (geckoProjectNumber.MatchString(project) || !geckoProjectNumber.MatchString(parts[1])) {
		return ""
	}
	return name
}

func geckoExecutionError(message, reference string) error {
	if reference != "" {
		return fmt.Errorf("%s (execution: %s)", message, reference)
	}
	return fmt.Errorf("%s", message)
}

// Convert a short write without an error into a real output failure as required
// by io.Writer, including formatters that otherwise ignore the byte count.
type geckoCheckedWriter struct{ io.Writer }

func (w geckoCheckedWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func printGeckoResult(w io.Writer, format string, data map[string]interface{}, deleting bool) error {
	w = geckoCheckedWriter{w}
	switch format {
	case "json":
		return output.PrintJSON(w, data)
	case "yaml":
		return output.PrintResourceYAML(w, data)
	}
	if deleting {
		if _, err := fmt.Fprintf(w, "Deletion %s: rolebindings/%s (project namespace: %s); disappearance is not confirmed.\n", data["deletion_state"], data["name"], data["project_namespace"]); err != nil {
			return err
		}
		if note, ok := data["note"].(string); ok {
			_, err := fmt.Fprintln(w, note)
			return err
		}
		return nil
	}
	// Buffer the existing table helper so even its empty-list path (which ignores
	// writer errors) is followed by one checked write to the command's writer.
	var b strings.Builder
	if err := output.PrintResourceTable(&b, data, "rolebindings"); err != nil {
		return err
	}
	if note, ok := data["note"].(string); ok {
		fmt.Fprintln(&b, note)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
