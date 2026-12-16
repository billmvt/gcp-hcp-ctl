package workflows

import (
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"

	executions "cloud.google.com/go/workflows/executions/apiv1"
	pb "cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ID-010: count actual CreateExecution RPCs accepted by a local service using
// the pinned SDK/default call options, not calls to an outer command mock.
// This verifies client submission behavior only, not the GKE connector's DELETE.
type submissionServer struct {
	pb.UnimplementedExecutionsServer
	t              *testing.T
	mode           string
	creates, polls atomic.Int32
}

const submissionName = "projects/104268940915/locations/us-central1/workflows/gecko-delete/executions/actual-id"

func (s *submissionServer) CreateExecution(ctx context.Context, r *pb.CreateExecutionRequest) (*pb.Execution, error) {
	s.creates.Add(1)
	if r.Parent != "projects/infra-project/locations/us-central1/workflows/gecko-delete" {
		s.t.Errorf("wrong parent: %s", r.Parent)
	}
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(r.GetExecution().GetArgument()), &args); err != nil || len(args) != 3 || args["resource_type"] != "rolebindings" || args["project_namespace"] != "kube-customer" || args["name"] != "binding" {
		s.t.Errorf("wrong request: %v %v", args, err)
	}
	switch s.mode {
	case "unavailable":
		return nil, status.Error(codes.Unavailable, "response lost after recording initial submission")
	case "server-deadline":
		return nil, status.Error(codes.DeadlineExceeded, "response lost while caller deadline remains open")
	case "permission-denied":
		return nil, status.Error(codes.PermissionDenied, "private rejection detail")
	case "not-found":
		return nil, status.Error(codes.NotFound, "private rejection detail")
	case "timeout":
		<-ctx.Done()
		return nil, status.Error(codes.DeadlineExceeded, "response lost after recording initial submission")
	}
	return &pb.Execution{Name: submissionName, State: pb.Execution_ACTIVE}, nil
}
func (s *submissionServer) GetExecution(_ context.Context, r *pb.GetExecutionRequest) (*pb.Execution, error) {
	poll := s.polls.Add(1)
	if r.Name != submissionName {
		s.t.Errorf("wrong reference: %s", r.Name)
	}
	if s.mode == "active" || (s.mode == "polling" && poll == 1) {
		return &pb.Execution{Name: submissionName, State: pb.Execution_ACTIVE, StartTime: timestamppb.Now()}, nil
	}
	if s.mode == "failed" {
		return &pb.Execution{Name: submissionName, State: pb.Execution_FAILED, StartTime: timestamppb.Now(), Error: &pb.Execution_Error{Context: "PRIVATE CONTEXT", Payload: `{"code":"not_found"}`}}, nil
	}
	return &pb.Execution{Name: submissionName, State: pb.Execution_SUCCEEDED, StartTime: timestamppb.Now(), Result: `{"status":"success"}`}, nil
}
func submissionClient(t *testing.T, service *submissionServer) *Client {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterExecutionsServer(server, service)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///local-executions", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	sdk, err := executions.NewClient(context.Background(), option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdk.Close() })
	return &Client{Project: "infra-project", Region: "us-central1", execClient: sdk}
}
func TestExecuteNoAutomaticResubmissionAfterAmbiguousResponse(t *testing.T) {
	for _, mode := range []string{"unavailable", "timeout", "server-deadline"} {
		t.Run(mode, func(t *testing.T) {
			service := &submissionServer{t: t, mode: mode}
			client := submissionClient(t, service)
			for invocation := int32(1); invocation <= 2; invocation++ {
				duration := time.Second
				if mode == "server-deadline" {
					duration = 5 * time.Second
				}
				if mode == "timeout" {
					duration = 200 * time.Millisecond
				}
				ctx, cancel := context.WithTimeout(context.Background(), duration)
				name, err := client.Execute(ctx, "gecko-delete", map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"})
				if mode == "server-deadline" && ctx.Err() != nil {
					t.Fatal("caller must still have time to retry after the server deadline")
				}
				cancel()
				if err == nil || name != "" {
					t.Fatalf("unknown submission must fail without fabricated reference: %q %v", name, err)
				}
				if got := service.creates.Load(); got != invocation {
					t.Fatalf("CreateExecution RPCs=%d want %d; automatic resubmission", got, invocation)
				}
				if service.polls.Load() != 0 {
					t.Fatal("cannot poll an unknown reference")
				}
			}
		})
	}
}
func TestExecuteKnownReferenceAndPollingDoNotResubmit(t *testing.T) {
	service := &submissionServer{t: t, mode: "polling"}
	client := submissionClient(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	name, err := client.Execute(ctx, "gecko-delete", map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"})
	if err != nil || name != submissionName {
		t.Fatalf("%s %v", name, err)
	}
	for i := 0; i < 2; i++ {
		if _, err := client.WaitForCompletion(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if service.creates.Load() != 1 || service.polls.Load() != 3 {
		t.Fatal("polling must not resubmit")
	}
}
func TestFailedExecutionPreservesSeparatePayloadWithoutJSONExposure(t *testing.T) {
	service := &submissionServer{t: t, mode: "failed"}
	client := submissionClient(t, service)
	for _, fetch := range []func(context.Context, string) (*ExecutionResult, error){client.GetExecution, client.WaitForCompletion} {
		result, err := fetch(context.Background(), submissionName)
		if err != nil || result.State != "FAILED" || result.ErrorPayload != `{"code":"not_found"}` {
			t.Fatalf("%+v %v", result, err)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var parsed map[string]interface{}
		json.Unmarshal(data, &parsed)
		if _, ok := parsed["ErrorPayload"]; ok {
			t.Fatal("new payload must not change old serialized results")
		}
	}
}

func TestRunPreservesKnownExecutionOnLocalTimeoutWithoutResubmission(t *testing.T) {
	service := &submissionServer{t: t, mode: "active"}
	client := submissionClient(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	name, _, err := client.Run(ctx, "gecko-delete", map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"})
	if err == nil || name != submissionName || service.creates.Load() != 1 {
		t.Fatalf("reference=%q err=%v submissions=%d", name, err, service.creates.Load())
	}
}

func TestExecutePreservesTypedRejectionAndExistingDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		mode string
		code codes.Code
	}{{"permission-denied", codes.PermissionDenied}, {"not-found", codes.NotFound}} {
		t.Run(tc.mode, func(t *testing.T) {
			service := &submissionServer{t: t, mode: tc.mode}
			client := submissionClient(t, service)
			name, err := client.Execute(context.Background(), "gecko-delete", map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "kube-customer", "name": "binding"})
			if err == nil || name != "" || status.Code(err) != tc.code || service.creates.Load() != 1 || service.polls.Load() != 0 {
				t.Fatalf("lost structured status or resubmitted: %v", err)
			}
			want := wrapAuthError("executing workflow 'gecko-delete'", status.Error(tc.code, "private rejection detail")).Error()
			if err.Error() != want {
				t.Fatalf("generic command diagnostic changed: got %q want %q", err.Error(), want)
			}
		})
	}
}
