package controller

import (
	"testing"
	"time"

	"github.com/nais/pgrator/internal/initscheme"
	"github.com/nais/pgrator/internal/synchronizer/ownership"
	v1 "github.com/nais/pgrator/pkg/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPostgresStatusCheckpointIgnoresReconcileBookkeeping(t *testing.T) {
	r := &PostgresClusterReconciler{}
	original := &v1.Postgres{Status: &v1.PostgresStatus{ClusterName: "pg-orders"}}
	original.Status.ReconcilePhase = "Completed"

	t.Run("bookkeeping only", func(t *testing.T) {
		current := original.DeepCopy()
		current.Status.ReconcileTime = &metav1.Time{Time: time.Now()}
		current.Status.ReconcilePhase = "EvaluatingUpdate"
		current.Status.CorrelationID = "deploy-2"
		current.Status.ObservedGeneration = 7
		if r.StatusCheckpointRequired(current, original) {
			t.Error("checkpoint required for bookkeeping-only change")
		}
	})
	t.Run("resolved status", func(t *testing.T) {
		current := original.DeepCopy()
		current.Status.ClusterName = "pg-orders-restored"
		if !r.StatusCheckpointRequired(current, original) {
			t.Error("checkpoint not required for resolved status change")
		}
	})
}

// The guard may read from a cache that has not seen our own status writes. It
// must reject spec changes since preparation, not resource version movement.
func TestProtectPostgresComparesGeneration(t *testing.T) {
	sch := runtime.NewScheme()
	initscheme.InitScheme(sch)
	stored := &v1.Postgres{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "team", UID: "orders-uid", Generation: 3, Finalizers: []string{"postgres.nais.io"}}}

	for _, tc := range []struct {
		name       string
		generation int64
		wantErr    bool
	}{
		{name: "status write since preparation", generation: 3},
		{name: "spec change since preparation", generation: 2, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(sch).WithObjects(stored.DeepCopy()).Build()
			live := &v1.Postgres{}
			requireNoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(stored), live))
			prepared := live.DeepCopy()
			prepared.ResourceVersion = "12345" // moved by a status checkpoint the reader has not seen
			prepared.Generation = tc.generation

			err := (&protectPostgres{postgres: prepared}).Do(t.Context(), c, sch, ownership.NewOwnerManager("postgres/owner"))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && prepared.ResourceVersion != "12345" {
				t.Errorf("ResourceVersion = %q, guard must not move it back to the read copy", prepared.ResourceVersion)
			}
		})
	}
}
