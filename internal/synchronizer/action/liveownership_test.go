package action

import (
	"context"
	"slices"
	"testing"

	"github.com/nais/pgrator/internal/synchronizer/ownership"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The desired object may be planned from a cached copy that is behind the live
// object. Updating must keep finalizers and co-owners added since, and must not
// restore ones removed since.
func TestUpdateActionsTakeOwnershipMetadataFromLiveObject(t *testing.T) {
	owner := newExclusiveOwner("first")
	coOwner := newExclusiveOwner("second")
	const finalizer = "example.io/cleanup"

	actions := []struct {
		name string
		new  func(client.Object) Action
	}{
		{name: "CreateOrUpdate", new: func(o client.Object) Action {
			return CreateOrUpdate(o, owner, noConditions, &mockRecorder{})
		}},
		{name: "ExclusiveCreateOrUpdate", new: func(o client.Object) Action {
			return ExclusiveCreateOrUpdate(o, owner, noConditions, &mockRecorder{})
		}},
	}
	cases := []struct {
		name          string
		liveExtra     bool // live has finalizer and co-owner, cached copy does not
		wantExtraKept bool
	}{
		{name: "added since cache are kept", liveExtra: true, wantExtraKept: true},
		{name: "removed since cache are not restored", liveExtra: false, wantExtraKept: false},
	}

	for _, act := range actions {
		for _, tc := range cases {
			t.Run(act.name+"/"+tc.name, func(t *testing.T) {
				scheme := newExclusiveCreateOrUpdateScheme(t)
				owners := ownership.NewOwnerManager("postgresbinding/owner")

				live := newExclusiveSecret(owner, "initial")
				owners.AddOwnerAnnotation(live, owner)
				cached := newExclusiveSecret(owner, "refreshed")
				owners.AddOwnerAnnotation(cached, owner)
				stale := live
				if !tc.liveExtra {
					stale = cached
				}
				stale.Finalizers = []string{finalizer}
				owners.AddOwnerAnnotation(stale, coOwner)

				k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
				if err := act.new(cached).Do(context.Background(), k8sClient, scheme, owners); err != nil {
					t.Fatalf("perform: %v", err)
				}

				got := &corev1.Secret{}
				if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(live), got); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if got.StringData["value"] != "refreshed" {
					t.Errorf("value = %q, want %q", got.StringData["value"], "refreshed")
				}
				if !owners.HasOwnerAnnotation(got, owner) {
					t.Errorf("owner annotations = %v, want action owner", owners.GetOwnerAnnotations(got))
				}
				if got := slices.Contains(got.Finalizers, finalizer); got != tc.wantExtraKept {
					t.Errorf("finalizer present = %v, want %v", got, tc.wantExtraKept)
				}
				if got := owners.HasOwnerAnnotation(got, coOwner); got != tc.wantExtraKept {
					t.Errorf("co-owner present = %v, want %v", got, tc.wantExtraKept)
				}
			})
		}
	}
}
