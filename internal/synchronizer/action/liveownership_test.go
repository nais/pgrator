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

// The desired object may be planned from a cached copy that predates a
// finalizer or co-owner added on the live object. Updating must keep both.
func TestUpdateActionsKeepLiveFinalizersAndOwners(t *testing.T) {
	owner := newExclusiveOwner("first")
	coOwner := newExclusiveOwner("second")

	for _, tc := range []struct {
		name string
		new  func(client.Object) Action
	}{
		{name: "CreateOrUpdate", new: func(o client.Object) Action {
			return CreateOrUpdate(o, owner, noConditions, &mockRecorder{})
		}},
		{name: "ExclusiveCreateOrUpdate", new: func(o client.Object) Action {
			return ExclusiveCreateOrUpdate(o, owner, noConditions, &mockRecorder{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newExclusiveCreateOrUpdateScheme(t)
			owners := ownership.NewOwnerManager("postgresbinding/owner")

			live := newExclusiveSecret(owner, "initial")
			live.Finalizers = []string{"example.io/cleanup"}
			owners.AddOwnerAnnotation(live, owner)
			owners.AddOwnerAnnotation(live, coOwner)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()

			desired := newExclusiveSecret(owner, "refreshed")
			owners.AddOwnerAnnotation(desired, owner)
			if err := tc.new(desired).Do(context.Background(), k8sClient, scheme, owners); err != nil {
				t.Fatalf("perform: %v", err)
			}

			got := &corev1.Secret{}
			if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(live), got); err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.StringData["value"] != "refreshed" {
				t.Errorf("value = %q, want %q", got.StringData["value"], "refreshed")
			}
			if !slices.Contains(got.Finalizers, "example.io/cleanup") {
				t.Errorf("finalizers = %v, want live finalizer kept", got.Finalizers)
			}
			if !owners.HasOwnerAnnotation(got, coOwner) || !owners.HasOwnerAnnotation(got, owner) {
				t.Errorf("owner annotations = %v, want both owners kept", owners.GetOwnerAnnotations(got))
			}
		})
	}
}
