package pam

import (
	"context"
	"fmt"
	"strings"
	"time"

	pb "cloud.google.com/go/privilegedaccessmanager/apiv1/privilegedaccessmanagerpb"
	"google.golang.org/api/iterator"
)

// HasActiveOwnGrant checks only grants created by the authenticated API caller.
// HAD_CREATED is evaluated by PAM, using the same ADC as the workflow client;
// no separate gcloud identity (which could differ from ADC) is consulted.
// This method never creates, approves, renews or waits for a grant.
func (c *Client) HasActiveOwnGrant(ctx context.Context, entitlement string, now func() time.Time) (bool, error) {
	it := c.client.SearchGrants(ctx, &pb.SearchGrantsRequest{
		Parent: entitlement, CallerRelationship: pb.SearchGrantsRequest_HAD_CREATED,
	})
	var grants []*pb.Grant
	for {
		grant, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return false, fmt.Errorf("PAM grant lookup failed")
		}
		grants = append(grants, grant)
	}
	return verifyOwnGrants(grants, entitlement, now())
}

// Input must come from SearchGrants(HAD_CREATED), not ListGrants. The server
// establishes caller ownership; the checks below bind it to the selected target
// and verify precise activation/duration instead of RemainingTime's display rounding.
func verifyOwnGrants(grants []*pb.Grant, entitlement string, now time.Time) (bool, error) {
	for _, g := range grants {
		if g == nil {
			return false, fmt.Errorf("PAM grant verification failed")
		}
		suffix := strings.TrimPrefix(g.Name, entitlement+"/grants/")
		if suffix == g.Name || suffix == "" || strings.Contains(suffix, "/") || g.Requester == "" {
			return false, fmt.Errorf("PAM grant identity verification failed")
		}
		if _, known := pb.Grant_State_name[int32(g.State)]; !known || g.State == pb.Grant_STATE_UNSPECIFIED {
			return false, fmt.Errorf("PAM grant state cannot be verified")
		}
		if g.State != pb.Grant_ACTIVE {
			continue
		}
		if g.ExternallyModified || g.RequestedDuration == nil || g.RequestedDuration.CheckValid() != nil || g.RequestedDuration.Seconds > int64((1<<63-1)/int64(time.Second))-1 || g.RequestedDuration.AsDuration() <= 0 {
			return false, fmt.Errorf("PAM grant expiry cannot be verified")
		}
		var activated time.Time
		for _, event := range g.GetTimeline().GetEvents() {
			if event.GetActivated() == nil {
				continue
			}
			if !activated.IsZero() || event.EventTime == nil || event.EventTime.CheckValid() != nil {
				return false, fmt.Errorf("PAM grant expiry cannot be verified")
			}
			activated = event.EventTime.AsTime()
		}
		// An absent audit trail means access was never granted, not merely that
		// access has not been removed. Require verifiable evidence of access.
		trail := g.GetAuditTrail()
		if trail == nil || trail.AccessGrantTime == nil || trail.AccessGrantTime.CheckValid() != nil {
			return false, fmt.Errorf("PAM grant access cannot be verified")
		}
		granted := trail.AccessGrantTime.AsTime()
		if granted.IsZero() || granted.After(now) || activated.IsZero() || activated.After(now) || trail.AccessRemoveTime != nil {
			return false, fmt.Errorf("PAM grant expiry cannot be verified")
		}
		if activated.Add(g.RequestedDuration.AsDuration()).After(now) {
			return true, nil
		}
	}
	return false, nil
}
