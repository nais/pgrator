package synchronizer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nais/pgrator/internal/synchronizer/action"
	"github.com/nais/pgrator/internal/synchronizer/events"
	"github.com/nais/pgrator/internal/synchronizer/ownership"
	"github.com/nais/pgrator/internal/synchronizer/reconciler"
	"github.com/nais/pgrator/pkg/api"
	v1 "github.com/nais/pgrator/pkg/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kevents "k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// update, when set, stands in for a reconciler that discovers something during reconciliation and
// records it on the object it was handed.
type stubReconciler struct {
	prepare      func(*v1.Valkey) error
	update       func(*v1.Valkey) []action.Action
	ownedTypes   []reconciler.OwnedType
	onUpdateSeen func(reconciler.RelatedObjects)
	checkpoint   bool
}

func (s stubReconciler) StatusCheckpointRequired(_, _ *v1.Valkey) bool { return s.checkpoint }

func (stubReconciler) Name() string                         { return "valkey" }
func (stubReconciler) New() *v1.Valkey                      { return &v1.Valkey{} }
func (s stubReconciler) OwnedTypes() []reconciler.OwnedType { return s.ownedTypes }
func (stubReconciler) AdditionalTypes() []client.Object     { return nil }

func (s stubReconciler) Prepare(_ context.Context, _ client.Reader, obj *v1.Valkey) (struct{}, ctrl.Result, error) {
	if s.prepare == nil {
		return struct{}{}, ctrl.Result{}, nil
	}
	return struct{}{}, ctrl.Result{}, s.prepare(obj)
}

func (s stubReconciler) Update(obj *v1.Valkey, _ struct{}, related reconciler.RelatedObjects) ([]action.Action, ctrl.Result, error) {
	if s.onUpdateSeen != nil {
		s.onUpdateSeen(related)
	}
	if s.update == nil {
		return nil, ctrl.Result{}, nil
	}
	return s.update(obj), ctrl.Result{}, nil
}

func (stubReconciler) Delete(*v1.Valkey, struct{}, reconciler.RelatedObjects) ([]action.Action, ctrl.Result, error) {
	return nil, ctrl.Result{}, nil
}

// setCondition stands in for the condition an ordinary action records on its owner while running.
type setCondition struct {
	obj       client.Object
	owner     api.NaisObject
	condition metav1.Condition
}

func (a *setCondition) Do(context.Context, client.Client, *runtime.Scheme, ownership.OwnerManager) error {
	a.owner.GetStatus().SetCondition(a.condition)
	return nil
}

func (a *setCondition) GetObject() client.Object { return a.obj }

func (a *setCondition) GetOwner() api.NaisObject { return a.owner }

func TestRetryStatusUpdate(t *testing.T) {
	const (
		namespace   = "retry-status"
		donePhase   = "Completed"
		storedUID   = "stored-uid"
		replacedUID = "replaced-uid"
	)

	ctx := context.Background()

	newValkey := func(name string, uid types.UID) *v1.Valkey {
		return &v1.Valkey{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: uid},
			Spec:       v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_0},
		}
	}

	setup := func(t *testing.T, stored *v1.Valkey) (*Synchronizer[*v1.Valkey, struct{}], client.Client) {
		t.Helper()

		sch := runtime.NewScheme()
		if err := v1.AddToScheme(sch); err != nil {
			t.Fatalf("adding types to scheme: %v", err)
		}

		k8sClient := fake.NewClientBuilder().
			WithScheme(sch).
			WithObjects(stored).
			WithStatusSubresource(&v1.Valkey{}).
			Build()

		return &Synchronizer[*v1.Valkey, struct{}]{client: k8sClient, scheme: sch, reconciler: stubReconciler{}}, k8sClient
	}

	get := func(t *testing.T, k8sClient client.Client, name string) *v1.Valkey {
		t.Helper()

		fetched := &v1.Valkey{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, fetched); err != nil {
			t.Fatalf("reading %q: %v", name, err)
		}
		return fetched
	}

	t.Run("re-applies the status after the object was written mid-reconcile", func(t *testing.T) {
		s, k8sClient := setup(t, newValkey("adopting", storedUID))

		inFlight := get(t, k8sClient, "adopting")

		concurrent := get(t, k8sClient, "adopting")
		concurrent.Spec.Version = v1.ValkeyVersionV9_1
		if err := k8sClient.Update(ctx, concurrent); err != nil {
			t.Fatalf("writing the object out of band: %v", err)
		}

		inFlight.GetStatus().SetReconcilePhase(donePhase)
		if err := k8sClient.Status().Update(ctx, inFlight); !apierrors.IsConflict(err) {
			t.Fatalf("expected the closing write to conflict, got %v", err)
		}

		if err := s.retryStatusUpdate(ctx, inFlight); err != nil {
			t.Fatalf("retrying the status update: %v", err)
		}

		if got := get(t, k8sClient, "adopting").GetStatus().GetReconcilePhase(); got != donePhase {
			t.Errorf("reconcile phase = %q, want %q", got, donePhase)
		}
	})

	t.Run("leaves the status alone when the object has been replaced", func(t *testing.T) {
		s, k8sClient := setup(t, newValkey("replaced", replacedUID))

		inFlight := get(t, k8sClient, "replaced")
		inFlight.UID = storedUID
		inFlight.GetStatus().SetReconcilePhase(donePhase)

		if err := s.retryStatusUpdate(ctx, inFlight); err != nil {
			t.Fatalf("retrying the status update: %v", err)
		}

		if got := get(t, k8sClient, "replaced").GetStatus().GetReconcilePhase(); got != "" {
			t.Errorf("reconcile phase = %q, want it untouched", got)
		}
	})
}

func reconcileOnce(t *testing.T, stored *v1.Valkey, r stubReconciler) client.Client {
	t.Helper()

	sch := runtime.NewScheme()
	if err := v1.AddToScheme(sch); err != nil {
		t.Fatalf("adding types to scheme: %v", err)
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(stored).
		WithStatusSubresource(&v1.Valkey{}).
		Build()

	s := NewSynchronizer(k8sClient, sch, r, events.NewRecorder(kevents.NewFakeRecorder(100)))
	if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stored)}); err != nil {
		t.Fatalf("reconciling: %v", err)
	}
	return k8sClient
}

// The write on the Prepare error path exists to save what Prepare stamped, so a Prepare that fails
// without touching the object has nothing for it to save.
func TestReconcileDoesNotPatchWhenPrepareChangedNothing(t *testing.T) {
	stored := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "untouched",
			Namespace:  "prepare-failure",
			UID:        "prepare-failure-uid",
			Finalizers: []string{"valkey"},
		},
		Spec: v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_1},
	}

	sch := runtime.NewScheme()
	if err := v1.AddToScheme(sch); err != nil {
		t.Fatalf("adding types to scheme: %v", err)
	}

	patches := 0
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(stored).
		WithStatusSubresource(&v1.Valkey{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := stubReconciler{prepare: func(*v1.Valkey) error { return errors.New("no Postgres named \"missing\"") }}
	s := NewSynchronizer(k8sClient, sch, r, events.NewRecorder(kevents.NewFakeRecorder(100)))

	if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stored)}); err == nil {
		t.Fatal("expected the Prepare error to propagate")
	}

	if patches != 0 {
		t.Errorf("patch calls = %d, want 0", patches)
	}
}

func TestReconcileWritesStatusOnceUnlessCheckpointRequired(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint=%t", checkpoint), func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := v1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			obj := &v1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "team", UID: "uid", Finalizers: []string{"valkey"}}}
			writes := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithStatusSubresource(obj).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					return c.SubResource(name).Update(ctx, obj, opts...)
				}}).Build()
			r := stubReconciler{checkpoint: checkpoint, update: func(owner *v1.Valkey) []action.Action {
				stored := storedValkey(t, c, obj)
				if checkpoint && stored.GetStatus().GetReconcilePhase() != "EvaluatingUpdate" {
					t.Fatal("actions evaluated before checkpoint was persisted")
				}
				return nil
			}}
			s := NewSynchronizer(c, scheme, r, events.NewRecorder(kevents.NewFakeRecorder(100)))
			if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
				t.Fatal(err)
			}
			want := 1
			if checkpoint {
				want++
			}
			if writes != want {
				t.Fatalf("status writes=%d, want %d", writes, want)
			}
			if storedValkey(t, c, obj).GetStatus().GetReconcilePhase() != "Completed" {
				t.Fatal("closing status not persisted")
			}
		})
	}
}

func storedValkey(t *testing.T, k8sClient client.Client, obj *v1.Valkey) *v1.Valkey {
	t.Helper()

	fetched := &v1.Valkey{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(obj), fetched); err != nil {
		t.Fatalf("reading %q: %v", obj.GetName(), err)
	}
	return fetched
}

func TestReconcileReturnsClosingStatusWriteFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	obj := &v1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "team", UID: "uid", Finalizers: []string{"valkey"}}}
	want := errors.New("status write failed")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithStatusSubresource(obj).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return want
		}}).Build()
	s := NewSynchronizer(c, scheme, stubReconciler{}, events.NewRecorder(kevents.NewFakeRecorder(100)))
	if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); !errors.Is(err, want) {
		t.Fatalf("reconcile error=%v, want %v", err, want)
	}
}

func TestTerminalPreparationFailureRetriesUntilStatusIsPersisted(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	obj := &v1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "team", UID: "uid"}}
	writeErr := errors.New("status write failed")
	writes := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithStatusSubresource(obj).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				return writeErr
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		}}).Build()
	r := stubReconciler{
		prepare: func(owner *v1.Valkey) error {
			owner.GetStatus().SetCondition(metav1.Condition{
				Type: "RecoveryFailed", Status: metav1.ConditionTrue, Reason: "Unrecoverable",
			})
			return reconcile.TerminalError(errors.New("recovery failed"))
		},
		update: func(*v1.Valkey) []action.Action {
			t.Fatal("update must not run after terminal preparation failure")
			return nil
		},
	}
	s := NewSynchronizer(c, scheme, r, events.NewRecorder(kevents.NewFakeRecorder(100)))
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	if _, err := s.Reconcile(context.Background(), request); !errors.Is(err, writeErr) || errors.Is(err, reconcile.TerminalError(nil)) {
		t.Fatalf("status failure must be retried, got %v", err)
	}
	if _, err := s.Reconcile(context.Background(), request); !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Fatalf("persisted terminal failure must not be retried, got %v", err)
	}
	conditions := storedValkey(t, c, obj).GetStatus().GetConditions()
	if len(conditions) != 1 || conditions[0].Type != "RecoveryFailed" || conditions[0].Status != metav1.ConditionTrue {
		t.Fatalf("terminal condition not persisted: %v", conditions)
	}
}

// A reconciler that resolves a value during reconciliation has nowhere to put it but the object it
// was handed, so whatever it leaves there has to reach the API server.
func TestReconcilePersistsSpecChangedByReconciler(t *testing.T) {
	stored := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "adopting",
			Namespace:  "spec-persist",
			UID:        "spec-persist-uid",
			Finalizers: []string{"valkey"},
		},
		Spec: v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_0},
	}

	k8sClient := reconcileOnce(t, stored, stubReconciler{update: func(obj *v1.Valkey) []action.Action {
		obj.Spec.Version = v1.ValkeyVersionV9_1
		return nil
	}})

	if got := storedValkey(t, k8sClient, stored).Spec.Version; got != v1.ValkeyVersionV9_1 {
		t.Errorf("stored version = %q, want %q", got, v1.ValkeyVersionV9_1)
	}
}

// The object write that persists a finalizer must not carry the spec back to what was read, undoing
// what the reconciler resolved in the same pass.
func TestReconcilePersistsSpecAndFinalizerTogether(t *testing.T) {
	stored := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{Name: "adopting", Namespace: "spec-and-finalizer", UID: "spec-and-finalizer-uid"},
		Spec:       v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_0},
	}

	k8sClient := reconcileOnce(t, stored, stubReconciler{update: func(obj *v1.Valkey) []action.Action {
		obj.Spec.Version = v1.ValkeyVersionV9_1
		return nil
	}})

	got := storedValkey(t, k8sClient, stored)
	if got.Spec.Version != v1.ValkeyVersionV9_1 {
		t.Errorf("stored version = %q, want %q", got.Spec.Version, v1.ValkeyVersionV9_1)
	}
	if len(got.GetFinalizers()) != 1 || got.GetFinalizers()[0] != "valkey" {
		t.Errorf("finalizers = %v, want [valkey]", got.GetFinalizers())
	}
}

// Conditions are recorded on the owner while actions run, after the last phase write. Nothing may
// overwrite the object between there and the closing status update.
func TestReconcilePersistsConditionsSetByActions(t *testing.T) {
	const conditionType = "test/Observed"

	stored := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{Name: "conditioned", Namespace: "conditions", UID: "conditions-uid"},
		Spec:       v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_1},
	}

	k8sClient := reconcileOnce(t, stored, stubReconciler{update: func(obj *v1.Valkey) []action.Action {
		return []action.Action{&setCondition{
			obj:   &v1.Valkey{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: obj.GetNamespace()}},
			owner: obj,
			condition: metav1.Condition{
				Type:   conditionType,
				Status: metav1.ConditionTrue,
				Reason: "Reconciled",
			},
		}}
	}})

	conditions := storedValkey(t, k8sClient, stored).GetStatus().GetConditions()
	if len(conditions) != 1 || conditions[0].Type != conditionType {
		t.Errorf("stored conditions = %v, want one %q", conditions, conditionType)
	}
}

func TestReconcileScopesListQueriesToObjectNamespace(t *testing.T) {
	sch := runtime.NewScheme()
	if err := v1.AddToScheme(sch); err != nil {
		t.Fatalf("adding types to scheme: %v", err)
	}

	owner := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "team-a", UID: "target-uid"},
		Spec:       v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_1},
	}
	sameNSChild := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "child-same-ns",
			Namespace: "team-a",
			UID:       "child-same-uid",
			Annotations: map[string]string{
				"valkey/owner": "team-a:target",
			},
		},
	}
	otherNSChild := &v1.Valkey{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "child-other-ns",
			Namespace: "team-b",
			UID:       "child-other-uid",
			Annotations: map[string]string{
				"valkey/owner": "team-a:target",
			},
		},
	}

	var listNamespaces []string
	k8sClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(owner, sameNSChild, otherNSChild).
		WithStatusSubresource(&v1.Valkey{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listOpts := &client.ListOptions{}
				for _, opt := range opts {
					opt.ApplyToList(listOpts)
				}
				listNamespaces = append(listNamespaces, listOpts.Namespace)
				return c.List(ctx, list, opts...)
			},
		}).
		Build()

	var seenRelated reconciler.RelatedObjects
	r := stubReconciler{
		ownedTypes:   []reconciler.OwnedType{{Type: &v1.Valkey{}}},
		onUpdateSeen: func(rel reconciler.RelatedObjects) { seenRelated = rel },
	}
	s := NewSynchronizer(k8sClient, sch, r, events.NewRecorder(kevents.NewFakeRecorder(100)))
	if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)}); err != nil {
		t.Fatalf("reconciling: %v", err)
	}

	if len(listNamespaces) == 0 {
		t.Fatal("expected List calls during reconcile")
	}
	for i, ns := range listNamespaces {
		if ns != "team-a" {
			t.Errorf("List call %d had namespace %q, want %q", i, ns, "team-a")
		}
	}
	if seenRelated.GetMatching(sameNSChild) == nil {
		t.Error("expected same-namespace object in relatedObjects")
	}
	if seenRelated.GetMatching(otherNSChild) != nil {
		t.Error("did not expect other-namespace object in relatedObjects")
	}
}

func TestReconcileListsOwnedTypesFromCacheUnlessDeleting(t *testing.T) {
	sch := runtime.NewScheme()
	if err := v1.AddToScheme(sch); err != nil {
		t.Fatalf("adding types to scheme: %v", err)
	}

	for _, tc := range []struct {
		name      string
		deleting  bool
		wantCache bool
	}{
		{name: "live owner lists from cache", wantCache: true},
		{name: "deleting owner lists from API server", deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &v1.Valkey{
				ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "team-a", UID: "target-uid", Finalizers: []string{"valkey"}},
				Spec:       v1.ValkeySpec{Tier: v1.ValkeyTierSingleNode, Memory: v1.ValkeyMemory4GB, Version: v1.ValkeyVersionV9_1},
			}
			if tc.deleting {
				owner.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}

			var apiLists, cacheLists int
			countLists := func(n *int) interceptor.Funcs {
				return interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					*n++
					return c.List(ctx, list, opts...)
				}}
			}
			apiClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(owner).WithStatusSubresource(&v1.Valkey{}).
				WithInterceptorFuncs(countLists(&apiLists)).Build()
			cache := fake.NewClientBuilder().WithScheme(sch).WithInterceptorFuncs(countLists(&cacheLists)).Build()

			r := stubReconciler{ownedTypes: []reconciler.OwnedType{{Type: &v1.Valkey{}}}}
			s := NewSynchronizer(apiClient, sch, r, events.NewRecorder(kevents.NewFakeRecorder(100)), WithCachedOwnedLists(cache))
			if _, err := s.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)}); err != nil {
				t.Fatalf("reconciling: %v", err)
			}

			if tc.wantCache && (cacheLists == 0 || apiLists != 0) {
				t.Errorf("lists: cache=%d api=%d, want only cache", cacheLists, apiLists)
			}
			if !tc.wantCache && (apiLists == 0 || cacheLists != 0) {
				t.Errorf("lists: cache=%d api=%d, want only API server", cacheLists, apiLists)
			}
		})
	}
}
