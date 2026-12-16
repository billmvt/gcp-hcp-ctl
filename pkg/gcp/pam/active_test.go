package pam

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	pamapi "cloud.google.com/go/privilegedaccessmanager/apiv1"
	pb "cloud.google.com/go/privilegedaccessmanager/apiv1/privilegedaccessmanagerpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const activeEntitlement = "projects/infra-project/locations/global/entitlements/gecko-workflows-invoker"

func activeGrant(now time.Time) *pb.Grant {
	return &pb.Grant{
		Name: activeEntitlement + "/grants/grant-id", Requester: "caller@example.test", State: pb.Grant_ACTIVE,
		AuditTrail:        &pb.Grant_AuditTrail{AccessGrantTime: timestamppb.New(now.Add(-time.Second))},
		RequestedDuration: durationpb.New(time.Minute), Timeline: &pb.Grant_Timeline{Events: []*pb.Grant_Timeline_Event{{EventTime: timestamppb.New(now.Add(-time.Second)), Event: &pb.Grant_Timeline_Event_Activated_{Activated: &pb.Grant_Timeline_Event_Activated{}}}}},
	}
}
func TestVerifyOwnGrantsPreciseExpiry(t *testing.T) {
	now := time.Unix(1000, 123456789)
	cases := []struct {
		name         string
		change       func(*pb.Grant)
		active, fail bool
	}{
		{name: "active", active: true},
		{name: "one nanosecond remaining", active: true, change: func(g *pb.Grant) { g.RequestedDuration = durationpb.New(time.Second + time.Nanosecond) }},
		{name: "exact expiry", change: func(g *pb.Grant) { g.RequestedDuration = durationpb.New(time.Second) }},
		{name: "expired", change: func(g *pb.Grant) { g.RequestedDuration = durationpb.New(time.Nanosecond) }},
		{name: "revoked", change: func(g *pb.Grant) { g.State = pb.Grant_REVOKED }},
		{name: "activating", change: func(g *pb.Grant) { g.State = pb.Grant_ACTIVATING }},
		{name: "approval awaited", change: func(g *pb.Grant) { g.State = pb.Grant_APPROVAL_AWAITED }},
		{name: "other caller not verified", fail: true, change: func(g *pb.Grant) { g.Requester = "" }},
		{name: "wrong project", fail: true, change: func(g *pb.Grant) {
			g.Name = "projects/other/locations/global/entitlements/gecko-workflows-invoker/grants/g"
		}},
		{name: "wrong entitlement", fail: true, change: func(g *pb.Grant) {
			g.Name = "projects/infra-project/locations/global/entitlements/workflows-invoker/grants/g"
		}},
		{name: "wrong location", fail: true, change: func(g *pb.Grant) {
			g.Name = "projects/infra-project/locations/region/entitlements/gecko-workflows-invoker/grants/g"
		}},
		{name: "absent audit trail", fail: true, change: func(g *pb.Grant) { g.AuditTrail = nil }},
		{name: "absent access grant time", fail: true, change: func(g *pb.Grant) { g.AuditTrail.AccessGrantTime = nil }},
		{name: "invalid access grant time", fail: true, change: func(g *pb.Grant) { g.AuditTrail.AccessGrantTime = &timestamppb.Timestamp{Seconds: 1 << 62} }},
		{name: "zero access grant time", fail: true, change: func(g *pb.Grant) { g.AuditTrail.AccessGrantTime = timestamppb.New(time.Time{}) }},
		{name: "future access grant time", fail: true, change: func(g *pb.Grant) { g.AuditTrail.AccessGrantTime = timestamppb.New(now.Add(time.Nanosecond)) }},
		{name: "no activation", fail: true, change: func(g *pb.Grant) { g.Timeline = nil }},
		{name: "invalid activation", fail: true, change: func(g *pb.Grant) { g.Timeline.Events[0].EventTime = &timestamppb.Timestamp{Seconds: 1 << 62} }},
		{name: "missing activation time", fail: true, change: func(g *pb.Grant) { g.Timeline.Events[0].EventTime = nil }},
		{name: "future activation", fail: true, change: func(g *pb.Grant) { g.Timeline.Events[0].EventTime = timestamppb.New(now.Add(time.Nanosecond)) }},
		{name: "duplicate activation", fail: true, change: func(g *pb.Grant) { g.Timeline.Events = append(g.Timeline.Events, g.Timeline.Events[0]) }},
		{name: "missing duration", fail: true, change: func(g *pb.Grant) { g.RequestedDuration = nil }},
		{name: "invalid duration", fail: true, change: func(g *pb.Grant) { g.RequestedDuration = &durationpb.Duration{Seconds: 1, Nanos: -1} }},
		{name: "negative duration", fail: true, change: func(g *pb.Grant) { g.RequestedDuration = durationpb.New(-time.Second) }},
		{name: "zero duration", fail: true, change: func(g *pb.Grant) { g.RequestedDuration = durationpb.New(0) }},
		{name: "overflow duration", fail: true, change: func(g *pb.Grant) { g.RequestedDuration = &durationpb.Duration{Seconds: 315576000000} }},
		{name: "external modification", fail: true, change: func(g *pb.Grant) { g.ExternallyModified = true }},
		{name: "access already removed", fail: true, change: func(g *pb.Grant) { g.AuditTrail.AccessRemoveTime = timestamppb.New(now) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := activeGrant(now)
			if tc.change != nil {
				tc.change(g)
			}
			got, err := verifyOwnGrants([]*pb.Grant{g}, activeEntitlement, now)
			if got != tc.active || (err != nil) != tc.fail {
				t.Fatalf("active=%v err=%v", got, err)
			}
		})
	}
	if got, err := verifyOwnGrants(nil, activeEntitlement, now); got || err != nil {
		t.Fatal("absence must be distinguishable")
	}
	if _, err := verifyOwnGrants([]*pb.Grant{nil}, activeEntitlement, now); err == nil {
		t.Fatal("nil is unverifiable")
	}
}

type ownGrantServer struct {
	pb.UnimplementedPrivilegedAccessManagerServer
	t     *testing.T
	now   time.Time
	calls atomic.Int32
}

func (s *ownGrantServer) SearchGrants(_ context.Context, r *pb.SearchGrantsRequest) (*pb.SearchGrantsResponse, error) {
	s.calls.Add(1)
	if r.Parent != activeEntitlement || r.CallerRelationship != pb.SearchGrantsRequest_HAD_CREATED {
		s.t.Errorf("identity scope not bound to API caller: %v", r)
	}
	return &pb.SearchGrantsResponse{Grants: []*pb.Grant{activeGrant(s.now)}}, nil
}
func TestHasActiveOwnGrantSDKCallerFilterAndExpiry(t *testing.T) {
	now := time.Unix(1000, 7)
	service := &ownGrantServer{t: t, now: now}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterPrivilegedAccessManagerServer(server, service)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("passthrough:///local-pam", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sdk, err := pamapi.NewClient(ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer sdk.Close()
	c := &Client{Project: "infra-project", client: sdk}
	got, err := c.HasActiveOwnGrant(ctx, activeEntitlement, func() time.Time {
		if service.calls.Load() == 0 {
			t.Error("clock must be sampled after lookup")
		}
		return now
	})
	if err != nil || !got {
		t.Fatalf("got %v %v", got, err)
	}
}
