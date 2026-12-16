package ops

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	pampb "cloud.google.com/go/privilegedaccessmanager/apiv1/privilegedaccessmanagerpb"
	executionpb "cloud.google.com/go/workflows/executions/apiv1/executionspb"
	pampkg "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/pam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/workflows"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const sdkLoggingExecution = "projects/infra-project/locations/us-central1/workflows/gecko-delete/executions/logging-test"
const sdkLoggingEntitlement = "projects/infra-project/locations/global/entitlements/gecko-workflows-invoker"
const sdkPrivateContext = "PRIVATE_EXECUTION_CONTEXT_SENTINEL"
const sdkPrivatePayload = "PRIVATE_EXECUTION_PAYLOAD_SENTINEL"
const sdkPrivateGrant = "PRIVATE_PAM_REQUESTER_SENTINEL@example.test"

type geckoLoggingServer struct {
	executionpb.UnimplementedExecutionsServer
	pampb.UnimplementedPrivilegedAccessManagerServer
}

func (*geckoLoggingServer) CreateExecution(context.Context, *executionpb.CreateExecutionRequest) (*executionpb.Execution, error) {
	return &executionpb.Execution{Name: sdkLoggingExecution, State: executionpb.Execution_ACTIVE}, nil
}
func (*geckoLoggingServer) GetExecution(context.Context, *executionpb.GetExecutionRequest) (*executionpb.Execution, error) {
	return &executionpb.Execution{Name: sdkLoggingExecution, State: executionpb.Execution_FAILED, StartTime: timestamppb.Now(), Error: &executionpb.Execution_Error{Context: sdkPrivateContext, Payload: `{"code":"internal","message":"` + sdkPrivatePayload + `"}`}}, nil
}
func (*geckoLoggingServer) SearchGrants(context.Context, *pampb.SearchGrantsRequest) (*pampb.SearchGrantsResponse, error) {
	activated := timestamppb.New(time.Now().Add(-time.Second))
	return &pampb.SearchGrantsResponse{Grants: []*pampb.Grant{{
		Name: sdkLoggingEntitlement + "/grants/logging-test", Requester: sdkPrivateGrant, State: pampb.Grant_ACTIVE,
		RequestedDuration: durationpb.New(time.Minute), AuditTrail: &pampb.Grant_AuditTrail{AccessGrantTime: activated},
		Timeline: &pampb.Grant_Timeline{Events: []*pampb.Grant_Timeline_Event{{EventTime: activated, Event: &pampb.Grant_Timeline_Event_Activated_{Activated: &pampb.Grant_Timeline_Event_Activated{}}}}},
	}}}, nil
}

// Run in fresh processes so the SDK's cached environment logger and process
// stderr are tested without racing other tests or requiring ADC. The generic
// client is a positive control: its default SDK logging must remain unchanged.
func TestGeckoSDKLoggingIsPayloadFree(t *testing.T) {
	if mode := os.Getenv("OSD_TEST_GECKO_SDK_LOGGING"); mode != "" {
		exerciseGeckoSDKLogging(t, mode)
		return
	}
	for _, mode := range []string{"gecko", "generic"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGeckoSDKLoggingIsPayloadFree$")
			cmd.Env = append(os.Environ(), "GOOGLE_SDK_GO_LOGGING_LEVEL=debug", "OSD_TEST_GECKO_SDK_LOGGING="+mode)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("local SDK logging subprocess failed: %v (raw output withheld)", err)
			}
			for _, sentinel := range []string{sdkPrivateContext, sdkPrivatePayload, sdkPrivateGrant} {
				present := strings.Contains(stderr.String(), sentinel)
				if present != (mode == "generic") {
					t.Fatalf("mode %s: unexpected presence of private SDK fixture data (payload withheld)", mode)
				}
			}
		})
	}
}

func exerciseGeckoSDKLogging(t *testing.T, mode string) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	service := &geckoLoggingServer{}
	executionpb.RegisterExecutionsServer(server, service)
	pampb.RegisterPrivilegedAccessManagerServer(server, service)
	serveResult := make(chan error, 1)
	go func() { serveResult <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		if err := <-serveResult; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error("local logging test server failed")
		}
	}()
	// Let each SDK own its connection, as in production. Sharing a single
	// WithGRPCConn across Workflows' metadata/execution clients would make
	// their independent Close calls report an already-closed connection.
	opts := []option.ClientOption{
		option.WithEndpoint("passthrough:///local-gecko-logging"),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() })),
	}
	var err error
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wf *workflows.Client
	var pam *pampkg.Client
	if mode == "gecko" {
		wf, err = newGeckoWorkflowClient(ctx, "infra-project", "us-central1", opts...)
	} else {
		wf, err = workflows.NewClient(ctx, "infra-project", "us-central1", opts...)
	}
	if err != nil {
		t.Fatal("workflow client setup failed")
	}
	defer func() {
		if wf.Close() != nil {
			t.Error("workflow client cleanup failed")
		}
	}()
	if mode == "gecko" {
		pam, err = newGeckoGrantReader(ctx, "infra-project", opts...)
	} else {
		pam, err = pampkg.NewClient(ctx, "infra-project", opts...)
	}
	if err != nil {
		t.Fatal("PAM client setup failed")
	}
	defer func() {
		if pam.Close() != nil {
			t.Error("PAM client cleanup failed")
		}
	}()
	name, err := wf.Execute(ctx, "gecko-delete", map[string]interface{}{"resource_type": "rolebindings", "project_namespace": "test", "name": "test"})
	if err != nil || name != sdkLoggingExecution {
		t.Fatal("local execution submission failed")
	}
	result, err := wf.WaitForCompletion(ctx, name)
	if err != nil || result == nil || result.State != "FAILED" || result.Error != sdkPrivateContext {
		t.Fatal("local failed execution was not received")
	}
	active, err := pam.HasActiveOwnGrant(ctx, sdkLoggingEntitlement, time.Now)
	if err != nil || !active {
		t.Fatal("local active grant verification failed")
	}
}
