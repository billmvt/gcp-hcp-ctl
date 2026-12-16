package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPrintClusterMaintenance(t *testing.T) {
	startTime, _ := time.Parse(time.RFC3339, "2026-10-03T02:00:00Z")
	exclusionStart, _ := time.Parse(time.RFC3339, "2026-12-20T00:00:00Z")
	exclusionEnd, _ := time.Parse(time.RFC3339, "2027-01-03T00:00:00Z")
	exclusions := []gcpv1.ControlPlaneMaintenanceExclusion{{
		Name:      "holiday-freeze",
		StartTime: metav1.NewTime(exclusionStart),
		EndTime:   metav1.NewTime(exclusionEnd),
	}}

	t.Run("renders window and exclusions", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"
		c.Spec.Maintenance = &gcpv1.ClusterMaintenanceSpec{
			Window: &gcpv1.ControlPlaneMaintenanceWindow{
				StartTime:       metav1.NewTime(startTime),
				DurationSeconds: 14400,
				Recurrence: gcpv1.ControlPlaneMaintenanceRecurrence{
					Frequency:  "weekly",
					DaysOfWeek: []string{"saturday"},
				},
			},
			Exclusions: &exclusions,
		}

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		got := buf.String()
		for _, want := range []string{
			"Upgrade Policy:",
			"Start Time:    2026-10-03T02:00:00Z",
			"Duration:      14400 seconds",
			"Frequency:     weekly",
			"Days:          saturday",
			"Exclusions:",
			"holiday-freeze:",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("omits section when maintenance is nil", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		if strings.Contains(buf.String(), "Upgrade Policy:") {
			t.Errorf("unexpected Upgrade Policy section in output:\n%s", buf.String())
		}
	})

	t.Run("renders window-less policy", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"
		c.Spec.Maintenance = &gcpv1.ClusterMaintenanceSpec{}

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		got := buf.String()
		if !strings.Contains(got, "Upgrade Policy:") {
			t.Errorf("missing Upgrade Policy section:\n%s", got)
		}
		if !strings.Contains(got, "Window:        none") {
			t.Errorf("missing 'Window: none' for absent window:\n%s", got)
		}
	})
}

func TestPrintClusterVersions(t *testing.T) {
	t.Run("renders target version with channel group and current version", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"
		c.Spec.Release.Version = "5.0.1"
		c.Spec.Release.ChannelGroup = "stable"
		c.Status.HostedClusterResult = &gcpv1.HostedClusterResult{Version: "5.0.0"}

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		got := buf.String()
		for _, want := range []string{
			"Target Version:  5.0.1 (stable)",
			"Current Version: 5.0.0",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "HC Version") {
			t.Errorf("output still contains the old HC Version label:\n%s", got)
		}
	})

	t.Run("omits version lines when both are unset", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		got := buf.String()
		if strings.Contains(got, "Target Version:") || strings.Contains(got, "Current Version:") {
			t.Errorf("unexpected version lines in output:\n%s", got)
		}
	})

	t.Run("omits current version when HostedClusterResult reports none", func(t *testing.T) {
		c := &gcpv1.Cluster{}
		c.Name = "my-cluster"
		c.Spec.Release.Version = "5.0.1"
		c.Status.HostedClusterResult = &gcpv1.HostedClusterResult{}

		var buf bytes.Buffer
		if err := printCluster(&buf, c, "text"); err != nil {
			t.Fatalf("printCluster: %v", err)
		}
		got := buf.String()
		if !strings.Contains(got, "Target Version:  5.0.1\n") {
			t.Errorf("missing target version line:\n%s", got)
		}
		if strings.Contains(got, "Current Version:") {
			t.Errorf("unexpected current version line:\n%s", got)
		}
	})
}

func TestClusterStatus(t *testing.T) {
	t.Run("When there are no conditions it should return Pending", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{},
		}
		if got := clusterStatus(c); got != "Pending" {
			t.Errorf("expected 'Pending', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is True it should return Ready", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionTrue},
				},
			},
		}
		if got := clusterStatus(c); got != "Ready" {
			t.Errorf("expected 'Ready', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is absent it should return Progressing", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "SomeOtherCondition", Status: metav1.ConditionTrue},
				},
			},
		}
		if got := clusterStatus(c); got != "Progressing" {
			t.Errorf("expected 'Progressing', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is False it should return Progressing", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "NotAvailable"},
				},
			},
		}
		if got := clusterStatus(c); got != "Progressing" {
			t.Errorf("expected 'Progressing', got %q", got)
		}
	})

	t.Run("When DeletionTimestamp is set it should return Deleting", func(t *testing.T) {
		now := metav1.NewTime(time.Now())
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionTrue},
				},
			},
		}
		if got := clusterStatus(c); got != "Deleting" {
			t.Errorf("expected 'Deleting', got %q", got)
		}
	})

	t.Run("When conditions exist but no HostedClusterAvailable it should return Progressing", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "SomeOtherCondition", Status: metav1.ConditionTrue},
				},
			},
		}
		if got := clusterStatus(c); got != "Progressing" {
			t.Errorf("expected 'Progressing', got %q", got)
		}
	})
}

func TestClusterStatusDetail(t *testing.T) {
	t.Run("When Ready it should return just Ready without parenthetical", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionTrue},
				},
			},
		}
		if got := clusterStatusDetail(c); got != "Ready" {
			t.Errorf("expected 'Ready', got %q", got)
		}
	})

	t.Run("When Pending it should return just Pending without parenthetical", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Status: gcpv1.ClusterStatus{},
		}
		if got := clusterStatusDetail(c); got != "Pending" {
			t.Errorf("expected 'Pending', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is False with message it should return Progressing with detail", func(t *testing.T) {
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "NotAvailable", Message: "Waiting for controllers", ObservedGeneration: 1},
				},
			},
		}
		got := clusterStatusDetail(c)
		if got != "Progressing (Waiting for controllers)" {
			t.Errorf("expected 'Progressing (Waiting for controllers)', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is False with reason but no message it should show reason", func(t *testing.T) {
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "NotAvailable", ObservedGeneration: 1},
				},
			},
		}
		got := clusterStatusDetail(c)
		if got != "Progressing (NotAvailable)" {
			t.Errorf("expected 'Progressing (NotAvailable)', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is False with reason equal to type and no message it should omit the parenthetical", func(t *testing.T) {
		// Mirrors gecko's actual behavior: hc_controller.go hard-codes
		// Reason to the literal condition Type ("HostedClusterAvailable")
		// and leaves Message empty, which previously rendered as the
		// useless "Progressing (HostedClusterAvailable)".
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "HostedClusterAvailable", ObservedGeneration: 1},
				},
			},
		}
		got := clusterStatusDetail(c)
		if got != "Progressing" {
			t.Errorf("expected 'Progressing', got %q", got)
		}
	})

	t.Run("When HostedClusterAvailable is False and observed generation lags it should show controller reconciling detail", func(t *testing.T) {
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Status: gcpv1.ClusterStatus{
				Conditions: []metav1.Condition{
					{Type: "HostedClusterAvailable", Status: metav1.ConditionFalse, Reason: "NotAvailable", Message: "old message", ObservedGeneration: 1},
				},
			},
		}
		got := clusterStatusDetail(c)
		if got != "Progressing (controller reconciling generation 2)" {
			t.Errorf("expected 'Progressing (controller reconciling generation 2)', got %q", got)
		}
	})

	t.Run("When Deleting it should return just Deleting without parenthetical", func(t *testing.T) {
		now := metav1.NewTime(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Status:     gcpv1.ClusterStatus{},
		}
		got := clusterStatusDetail(c)
		if got != "Deleting" {
			t.Errorf("expected 'Deleting', got %q", got)
		}
	})

	t.Run("When Deleting with progress it should show the full message in get but not list", func(t *testing.T) {
		now := metav1.NewTime(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		message := "2 of 5 resources still being deleted: hostedclusters clusters-123/my-cluster; waiting for 2 nodepools to be deleted"
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Status: gcpv1.ClusterStatus{Conditions: []metav1.Condition{
				{Type: "HostedClusterAvailable", Status: metav1.ConditionTrue},
				{Type: "DeletionProgressing", Status: metav1.ConditionTrue, Reason: "DeletionInProgress", Message: message},
			}},
		}
		if got, want := clusterStatusDetail(c), "Deleting ("+message+")"; got != want {
			t.Errorf("clusterStatusDetail() = %q, want %q", got, want)
		}
		if got := clusterStatus(c); got != "Deleting" {
			t.Errorf("clusterStatus() = %q, want Deleting", got)
		}
	})

	t.Run("When Deleting with no progress message it should show the reason", func(t *testing.T) {
		now := metav1.NewTime(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		c := &gcpv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Status: gcpv1.ClusterStatus{Conditions: []metav1.Condition{
				{Type: "DeletionProgressing", Status: metav1.ConditionTrue, Reason: "DeletionBlocked"},
			}},
		}
		if got := clusterStatusDetail(c); got != "Deleting (DeletionBlocked)" {
			t.Errorf("clusterStatusDetail() = %q, want Deleting (DeletionBlocked)", got)
		}
	})
}

func TestReleaseVersion(t *testing.T) {
	t.Run("When release version is set it should return it", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Spec: gcpv1.ClusterSpec{
				Release: gcpv1.ClusterReleaseSpec{Version: "5.0.0"},
			},
		}
		if got := releaseVersion(c); got != "5.0.0" {
			t.Errorf("expected '5.0.0', got %q", got)
		}
	})

	t.Run("When version is empty it should return <none>", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Spec: gcpv1.ClusterSpec{},
		}
		if got := releaseVersion(c); got != "<none>" {
			t.Errorf("expected '<none>', got %q", got)
		}
	})

	t.Run("When an observed version exists it should return that version", func(t *testing.T) {
		c := &gcpv1.Cluster{
			Spec: gcpv1.ClusterSpec{Release: gcpv1.ClusterReleaseSpec{Version: "5.0.0-ec.1"}},
			Status: gcpv1.ClusterStatus{
				HostedClusterResult: &gcpv1.HostedClusterResult{Version: "5.0.14"},
			},
		}
		if got := releaseVersion(c); got != "5.0.14" {
			t.Errorf("expected '5.0.14', got %q", got)
		}
	})
}

func TestPrintClusterVersionLabels(t *testing.T) {
	tests := []struct {
		name    string
		current string
		want    []string
		notWant []string
	}{
		{
			name:    "creating",
			want:    []string{"Target Version:  5.0.0-ec.1 (candidate)"},
			notWant: []string{"Current Version:"},
		},
		{
			name:    "upgrading",
			current: "5.0.14",
			want:    []string{"Current Version: 5.0.14", "Target Version:  5.0.0-ec.1 (candidate)"},
			notWant: []string{"Current Version: 5.0.0-ec.1"},
		},
		{
			name:    "completed",
			current: "5.0.0-ec.1",
			want:    []string{"Current Version: 5.0.0-ec.1", "Target Version:  5.0.0-ec.1 (candidate)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &gcpv1.Cluster{
				Spec: gcpv1.ClusterSpec{
					Release: gcpv1.ClusterReleaseSpec{Version: "5.0.0-ec.1", ChannelGroup: "candidate"},
				},
			}
			if tt.current != "" {
				c.Status.HostedClusterResult = &gcpv1.HostedClusterResult{Version: tt.current}
			}
			var buf bytes.Buffer
			if err := printCluster(&buf, c, "text"); err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("cluster output missing %q:\n%s", want, buf.String())
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(buf.String(), notWant) {
					t.Errorf("cluster output unexpectedly contains %q:\n%s", notWant, buf.String())
				}
			}
		})
	}
}

func TestListClusterVersions(t *testing.T) {
	for _, tt := range []struct {
		name       string
		versions   [][2]string // observed and desired versions
		wantRows   [][]string  // version and optional target columns
		wantTarget bool
	}{
		{
			name:     "completed",
			versions: [][2]string{{"5.0.9", "5.0.9"}},
			wantRows: [][]string{{"5.0.9"}},
		},
		{
			name:     "creating",
			versions: [][2]string{{"", "5.0.9"}},
			wantRows: [][]string{{"5.0.9"}},
		},
		{
			name:       "pending minor",
			versions:   [][2]string{{"5.0.19", "5.1"}},
			wantRows:   [][]string{{"5.0.19", "5.1"}},
			wantTarget: true,
		},
		{
			name:       "mixed",
			versions:   [][2]string{{"5.0.9", "5.0.9"}, {"5.0.19", "5.1.9"}, {"", "5.1.9"}},
			wantRows:   [][]string{{"5.0.9", "<none>"}, {"5.0.19", "5.1.9"}, {"5.1.9", "<none>"}},
			wantTarget: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			list := gcpv1.ClusterList{TypeMeta: metav1.TypeMeta{APIVersion: gcpv1.GroupVersion.String(), Kind: "ClusterList"}}
			for i, versions := range tt.versions {
				c := gcpv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cluster-%d", i), Namespace: "my-project"},
					Spec: gcpv1.ClusterSpec{
						InfraID:  "infra",
						Release:  gcpv1.ClusterReleaseSpec{Version: versions[1]},
						Platform: gcpv1.ClusterPlatformSpec{GCP: &gcpv1.GCPClusterPlatform{Region: "us-central1", EndpointAccess: "Public"}},
					},
				}
				if versions[0] != "" {
					c.Status.HostedClusterResult = &gcpv1.HostedClusterResult{Version: versions[0]}
				}
				list.Items = append(list.Items, c)
			}
			body, err := json.Marshal(list)
			if err != nil {
				t.Fatal(err)
			}
			client := clusterTestClient(t, http.StatusOK, string(body))
			err, out, _ := executeClusterTestCommand(t, client, context.Background(), "list")
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != len(tt.wantRows)+1 {
				t.Fatalf("unexpected list output:\n%s", out)
			}
			if got := strings.Contains(lines[0], "TARGET VERSION"); got != tt.wantTarget {
				t.Errorf("target column present = %v, want %v:\n%s", got, tt.wantTarget, out)
			}
			for i, want := range tt.wantRows {
				fields := strings.Fields(lines[i+1])
				if len(fields) != 7+len(want) {
					t.Fatalf("unexpected columns in row %d: %q", i, lines[i+1])
				}
				for j, version := range want {
					if fields[4+j] != version {
						t.Errorf("row %d version column %d = %q, want %q", i, j, fields[4+j], version)
					}
				}
			}
		})
	}
}

func TestFindCondition(t *testing.T) {
	t.Run("When condition exists it should return a pointer to it", func(t *testing.T) {
		conditions := []metav1.Condition{
			{Type: "Ready", Status: metav1.ConditionTrue},
			{Type: "Available", Status: metav1.ConditionFalse},
		}
		got := meta.FindStatusCondition(conditions, "Available")
		if got == nil {
			t.Fatal("expected non-nil condition")
		}
		if got.Status != metav1.ConditionFalse {
			t.Errorf("expected False, got %q", got.Status)
		}
	})

	t.Run("When condition does not exist it should return nil", func(t *testing.T) {
		conditions := []metav1.Condition{
			{Type: "Ready", Status: metav1.ConditionTrue},
		}
		if got := meta.FindStatusCondition(conditions, "Missing"); got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("When conditions list is empty it should return nil", func(t *testing.T) {
		if got := meta.FindStatusCondition(nil, "Ready"); got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})
}

const leakedResponse = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","message":"Bearer synthetic-token","details":{"causes":[{"message":"Authorization: Bearer synthetic-token alice@example.invalid https://user:password@example.invalid/?token=synthetic-token"}]}}`

func clusterTestClient(t *testing.T, code int, body string) *platformapi.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	client, err := platformapi.NewClientForTest(server.URL, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func executeClusterTestCommand(t *testing.T, client *platformapi.Client, ctx context.Context, args ...string) (error, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := &cobra.Command{Use: "osd", SilenceUsage: true}
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetContext(ctx)
	group := NewClusterCmd(&config.Config{})
	group.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		cmd.SetContext(context.WithValue(cmd.Context(), clientKey, client))
		return nil
	}
	root.AddCommand(group)
	root.SetArgs(append([]string{"cluster"}, args...))
	err := root.Execute()
	return err, stdout.String(), stderr.String()
}

func assertSafeClusterError(t *testing.T, err error, stdout, stderr, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if stdout != "" {
		t.Errorf("unexpected stdout: %q", stdout)
	}
	if stderr != "Error: "+want+"\n" {
		t.Errorf("stderr = %q, want %q", stderr, "Error: "+want+"\n")
	}
	for _, s := range []string{"synthetic-token", "Authorization:", "alice@example.invalid", "user:password", "Platform API", "GET clusters", "HTTP 40"} {
		if strings.Contains(fmt.Sprintf("%+v %v %s", err, err, stderr), s) {
			t.Errorf("leaked %q", s)
		}
	}
}

func TestClusterCommandErrorBoundary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       int
		body, want string
		args       []string
	}{
		{"list unauthorized", 401, leakedResponse, "listing clusters: not authenticated", []string{"list"}},
		{"list forbidden", 403, leakedResponse, "listing clusters: permission denied", []string{"list"}},
		{"set upgrade policy unauthorized", 401, leakedResponse, "setting upgrade policy: not authenticated", []string{"set-upgrade-policy", "test-cluster", "--start-time=2026-10-10T02:00:00Z", "--duration-seconds=14400", "--day=saturday"}},
		{"set upgrade policy forbidden", 403, leakedResponse, "setting upgrade policy: permission denied", []string{"set-upgrade-policy", "test-cluster", "--start-time=2026-10-10T02:00:00Z", "--duration-seconds=14400", "--day=saturday"}},
		{"get missing", 404, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound"}`, `looking up cluster "missing" in project "my-project": not found`, []string{"get", "missing"}},
		{"login missing", 404, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound"}`, `resolving cluster endpoint: looking up cluster "missing" in project "my-project": not found`, []string{"login", "missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := clusterTestClient(t, tc.code, tc.body)
			args := append([]string(nil), tc.args...)
			var kubeconfigPath string
			if tc.name == "login missing" {
				kubeconfigPath = filepath.Join(t.TempDir(), "must-not-exist")
				args = append(args, "--kubeconfig", kubeconfigPath)
			}
			err, out, stderr := executeClusterTestCommand(t, client, context.Background(), args...)
			assertSafeClusterError(t, err, out, stderr, tc.want)
			t.Logf("stderr: %q", stderr)
			if kubeconfigPath != "" {
				if _, statErr := os.Stat(kubeconfigPath); !os.IsNotExist(statErr) {
					t.Errorf("lookup failure wrote kubeconfig or stat failed: %v", statErr)
				}
			}
		})
	}
}

// TestClusterDeletePinsSuggestedGet checks the teardown guidance pins the
// suggested 'cluster get' to the deleted cluster's project.
func TestClusterDeletePinsSuggestedGet(t *testing.T) {
	client := clusterTestClient(t, 200, `{"apiVersion":"gcp.managed.openshift.io/v1","kind":"Cluster","metadata":{"name":"demo","namespace":"my-project"}}`)
	err, out, _ := executeClusterTestCommand(t, client, context.Background(), "delete", "demo", "--confirm")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "until 'osd cluster get demo --project my-project' reports it is not found") {
		t.Errorf("output %q does not pin the suggested get to the project", out)
	}
}

func TestClusterLoginInheritsExpiredParentDeadline(t *testing.T) {
	client := clusterTestClient(t, 200, `{}`)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	start := time.Now()
	kubeconfigPath := filepath.Join(t.TempDir(), "must-not-exist")
	err, out, stderr := executeClusterTestCommand(t, client, ctx, "login", "missing", "--kubeconfig", kubeconfigPath)
	assertSafeClusterError(t, err, out, stderr, `resolving cluster endpoint: looking up cluster "missing" in project "my-project": request timed out`)
	t.Logf("stderr: %q", stderr)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline sentinel lost: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("login waited instead of honoring inherited deadline")
	}
	if _, statErr := os.Stat(kubeconfigPath); !os.IsNotExist(statErr) {
		t.Errorf("timeout wrote kubeconfig or stat failed: %v", statErr)
	}
}

func TestDecorateCreateError(t *testing.T) {
	client := clusterTestClient(t, 500, `{}`)
	_, uncertain := client.Clusters().Create(context.Background(), client.Namespace(), &gcpv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"}})
	if uncertain == nil || !platformapi.IsUncertainOutcome(uncertain) {
		t.Fatal("expected uncertain Platform API error")
	}
	certainClient := clusterTestClient(t, 403, leakedResponse)
	_, certain := certainClient.Clusters().Get(context.Background(), certainClient.Namespace(), "missing")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"uncertain", uncertain},
		{"certain", certain},
		{"success", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decorateCreateError(tc.err)
			if tc.err == nil {
				if got != nil {
					t.Errorf("nil became %v", got)
				}
				return
			}
			if !strings.HasPrefix(got.Error(), "creating cluster: ") {
				t.Errorf("missing context: %v", got)
			}
			if platformapi.IsUncertainOutcome(got) != platformapi.IsUncertainOutcome(tc.err) {
				t.Errorf("predicate changed: %v", got)
			}
			var h *platformapi.HTTPError
			if !errors.As(got, &h) {
				t.Errorf("HTTP error inaccessible: %v", got)
			}
		})
	}
}
