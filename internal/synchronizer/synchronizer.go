package synchronizer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/nais/pgrator/internal/metrics"
	"github.com/nais/pgrator/internal/synchronizer/action"
	"github.com/nais/pgrator/internal/synchronizer/events"
	"github.com/nais/pgrator/internal/synchronizer/ownership"
	"github.com/nais/pgrator/internal/synchronizer/reconciler"
	"github.com/nais/pgrator/internal/synchronizer/relatedobjectsmap"
	"github.com/nais/pgrator/pkg/api"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type Synchronizer[T api.NaisObject, P any] struct {
	client     client.Client
	scheme     *runtime.Scheme
	reconciler reconciler.Reconciler[T, P]
	recorder   events.Recorder

	ownerManager      ownership.OwnerManager
	relevantListTypes map[schema.GroupVersionKind]reflect.Type

	// ownedListReader, when set, serves List calls for owned types. Owned types
	// are already watched, so listing them from the informer cache adds no
	// informers, and any cache update triggers a new reconcile.
	ownedListReader client.Reader
	ownedListTypes  map[schema.GroupVersionKind]bool
}

type Option func(*options)

type options struct {
	ownedListReader client.Reader
}

// WithCachedOwnedLists lists owned types through reader (typically the
// manager's cached client) while all other reads and writes use the client
// passed to NewSynchronizer.
func WithCachedOwnedLists(reader client.Reader) Option {
	return func(o *options) { o.ownedListReader = reader }
}

func NewSynchronizer[T api.NaisObject, P any](k8sClient client.Client, scheme *runtime.Scheme, r reconciler.Reconciler[T, P], recorder events.Recorder, opts ...Option) *Synchronizer[T, P] {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	owned := make([]client.Object, 0, len(r.OwnedTypes()))
	for _, ownedType := range r.OwnedTypes() {
		owned = append(owned, ownedType.Type)
	}
	ownedListTypes := make(map[schema.GroupVersionKind]bool)
	for gvk := range listTypesFor(owned, scheme) {
		ownedListTypes[gvk] = true
	}
	return &Synchronizer[T, P]{
		client:     k8sClient,
		scheme:     scheme,
		reconciler: r,
		recorder:   recorder,

		ownerManager:      ownership.NewOwnerManager(fmt.Sprintf("%s/owner", r.Name())),
		relevantListTypes: findRelevantListTypes(r, scheme),
		ownedListReader:   o.ownedListReader,
		ownedListTypes:    ownedListTypes,
	}
}

// listRelevant lists one relevant type in the owner's namespace, from the cache
// for owned types when configured and from the client otherwise. A deleting
// owner always lists from the client: finalizer removal must not be decided on
// a cache that may not yet contain recently created children.
func (s *Synchronizer[T, P]) listRelevant(ctx context.Context, gvk schema.GroupVersionKind, list client.ObjectList, owner client.Object) error {
	var listOpts []client.ListOption
	if owner.GetNamespace() != "" {
		listOpts = append(listOpts, client.InNamespace(owner.GetNamespace()))
	}
	var reader client.Reader = s.client
	if s.ownedListReader != nil && s.ownedListTypes[gvk] && owner.GetDeletionTimestamp().IsZero() {
		reader = s.ownedListReader
	}
	return reader.List(ctx, list, listOpts...)
}

func findRelevantListTypes[T api.NaisObject, P any](r reconciler.Reconciler[T, P], scheme *runtime.Scheme) map[schema.GroupVersionKind]reflect.Type {
	relevantTypes := make([]client.Object, 0, len(r.OwnedTypes())+len(r.AdditionalTypes()))
	for _, ownedType := range r.OwnedTypes() {
		relevantTypes = append(relevantTypes, ownedType.Type)
	}
	relevantTypes = append(relevantTypes, r.AdditionalTypes()...)
	return listTypesFor(relevantTypes, scheme)
}

func listTypesFor(relevantTypes []client.Object, scheme *runtime.Scheme) map[schema.GroupVersionKind]reflect.Type {
	listTypes := make(map[schema.GroupVersionKind]reflect.Type)
	for groupVersionKind, r := range scheme.AllKnownTypes() {
		for _, relevantType := range relevantTypes {
			relevantGvks, _, err := scheme.ObjectKinds(relevantType)
			if err != nil {
				return nil
			}
			for _, relevantGvk := range relevantGvks {
				if relevantGvk.Group == groupVersionKind.Group &&
					relevantGvk.Version == groupVersionKind.Version &&
					fmt.Sprintf("%sList", relevantGvk.Kind) == groupVersionKind.Kind {
					listTypes[groupVersionKind] = r
				}
			}
		}
	}
	return listTypes
}

// GetOwnerManager is intended for use in tests
func (s *Synchronizer[T, P]) GetOwnerManager() ownership.OwnerManager {
	return s.ownerManager
}

// nolint:gocyclo
func (s *Synchronizer[T, P]) Reconcile(ctx context.Context, req ctrl.Request) (returnResult ctrl.Result, returnErr error) {
	logger := logf.FromContext(ctx)
	startTime := time.Now()
	resourceType := s.reconciler.Name()

	obj := s.reconciler.New()
	err := s.client.Get(ctx, req.NamespacedName, obj)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("object not found, skipping reconciliation")
			// Clean up info metric for deleted resource
			metrics.RemoveResourceInfo(metrics.ResourceLabels{
				ResourceType: resourceType,
				Namespace:    req.Namespace,
				Name:         req.Name,
			})
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Everything the reconciler resolves during this pass lives on obj until the single write near
	// the end, so this is what that write is judged against.
	original := obj.DeepCopyObject().(client.Object)

	obj.GetStatus().SetReconcileTime(new(meta_v1.NewTime(time.Now())))
	obj.GetStatus().SetCorrelationID(obj.GetCorrelationId())

	updateStatus := func() error {
		obj.GetStatus().SetObservedGeneration(obj.GetGeneration())
		err := s.writeThrough(obj, func(shadow client.Object) error {
			return s.client.Status().Update(ctx, shadow)
		})
		if err != nil && !apierrors.IsNotFound(err) {
			if !apierrors.IsConflict(err) {
				logger.Error(err, "failed to update status")
			}
			return err
		}
		return nil
	}

	defer func() {
		err := updateStatus()
		if apierrors.IsConflict(err) {
			err = s.retryStatusUpdate(ctx, obj)
		}
		if err != nil && !s.deferredStatusUpdateIsStale(ctx, obj, err) {
			logger.Error(err, "deferred update of status failed")
			if returnErr == nil || errors.Is(returnErr, reconcile.TerminalError(nil)) {
				returnErr = err
			}
		}
	}()

	logger.V(1).Info("Reconciling", "namespace", obj.GetNamespace(), "name", obj.GetName())

	obj.GetStatus().SetReconcilePhase("Preparing")

	logger.V(1).Info("Preparing resources")

	prep, result, err := s.reconciler.Prepare(ctx, s.client, obj)
	if err != nil {
		logger.Error(err, "failed preparation stage")
		s.recorder.RecordErrorEvent(obj, "Preparing", err)
		metrics.IncReconcileError(resourceType, obj.GetNamespace(), "Preparing")
		metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
		return result, err
	}

	relatedObjects, err := s.findRelatedObjects(ctx, obj)
	if err != nil {
		logger.Error(err, "failed to find related objects")
		s.recorder.RecordErrorEvent(obj, "FindRelated", err)
		metrics.IncReconcileError(resourceType, obj.GetNamespace(), "FindRelated")
		metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
		return result, err
	}

	deletionTimestamp := obj.GetDeletionTimestamp()
	finalizer := s.reconciler.Name()
	if f, ok := s.reconciler.(reconciler.FinalizerNamer); ok {
		finalizer = f.FinalizerName()
	}
	finalizerFunc := controllerutil.AddFinalizer
	var actions []action.Action
	var deleteResult ctrl.Result
	if deletionTimestamp != nil {
		if controllerutil.ContainsFinalizer(obj, finalizer) {
			obj.GetStatus().SetReconcilePhase("EvaluatingDeletion")
			logger.V(1).Info("Evaluating deletion of resources")
			actions, result, err = s.reconciler.Delete(obj, prep, relatedObjects)
			if err != nil {
				logger.Error(err, "failed to calculate delete actions")
				s.recorder.RecordErrorEvent(obj, "EvaluatingDeletion", err)
				metrics.IncReconcileError(resourceType, obj.GetNamespace(), "EvaluatingDeletion")
				metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
				return result, err
			}
			deleteResult = result
			// Only remove the finalizer when the reconciler signals completion
			// (zero result). A non-zero result means the deletion is still in
			// progress and the reconciler expects to be called again.
			if deleteResult.IsZero() {
				finalizerFunc = controllerutil.RemoveFinalizer
			}
		}
	} else {
		obj.GetStatus().SetReconcilePhase("EvaluatingUpdate")
		logger.V(1).Info("Evaluating update of resources")
		if checkpoint, ok := any(s.reconciler).(reconciler.StatusCheckpointer[T]); ok && checkpoint.StatusCheckpointRequired(obj, original.(T)) {
			if err = updateStatus(); err != nil {
				return ctrl.Result{}, err
			}
		}
		actions, result, err = s.reconciler.Update(obj, prep, relatedObjects)
		if err != nil {
			logger.Error(err, "failed to calculate update actions")
			s.recorder.RecordErrorEvent(obj, "EvaluatingUpdate", err)
			metrics.IncReconcileError(resourceType, obj.GetNamespace(), "EvaluatingUpdate")
			metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
			return result, err
		}
	}

	obj.GetStatus().SetReconcilePhase("UpdatingOwnership")
	logger.V(1).Info("Updating ownership records")
	s.UpdatingOwnership(actions, relatedObjects)

	// Skip unreferenced resource detection during multi-phase deletion.
	// When the reconciler requests a requeue, owned resources that are not
	// yet referenced by actions should be preserved until the final phase.
	if deleteResult.IsZero() {
		obj.GetStatus().SetReconcilePhase("DetectingUnreferenced")
		logger.V(1).Info("Detecting unreferenced resources")

		actions, err = s.DetectUnreferenced(ctx, obj, actions)
		if err != nil {
			logger.Error(err, "unable to detect unreferenced resources")
			s.recorder.RecordErrorEvent(obj, "DetectUnreferenced", err)
			metrics.IncReconcileError(resourceType, obj.GetNamespace(), "DetectUnreferenced")
			metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
			return ctrl.Result{}, err
		}
	}

	obj.GetStatus().SetReconcilePhase("PerformingActions")
	logger.V(1).Info("Performing actions", "count", len(actions))

	actionResult, err := s.PerformActions(ctx, actions)
	if err != nil {
		logger.Error(err, "failed to perform reconciliation")
		s.recorder.RecordErrorEvent(obj, "PerformActions", err)
		metrics.IncReconcileError(resourceType, obj.GetNamespace(), "PerformActions")
		metrics.ObserveReconcileDuration(resourceType, "error", time.Since(startTime))
		return actionResult, err
	}

	// Preserve the Update() result (including its scheduled requeue) after
	// successful actions. PerformActions returns no independent schedule.
	// Delete() can override it during multi-phase deletion.
	if !deleteResult.IsZero() {
		result = deleteResult
	}

	finalizerFunc(obj, finalizer)
	original.SetResourceVersion(obj.GetResourceVersion()) // moved by the status writes, not a change to persist
	changed, err := changedIgnoringStatus(obj, original)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		if err := s.writeThrough(obj, func(shadow client.Object) error {
			return s.client.Update(ctx, shadow)
		}); err != nil {
			logger.Error(err, "failed to write the reconciled object")
			s.recorder.RecordErrorEvent(obj, "ObjectUpdate", err)
			return ctrl.Result{}, err
		}
	}

	obj.GetStatus().SetReconcilePhase("Completed")
	logger.V(1).Info("Successfully synchronized", "namespace", obj.GetNamespace(), "name", obj.GetName())

	// Record metrics for successful reconciliation
	metrics.ObserveReconcileDuration(resourceType, "success", time.Since(startTime))
	if deletionTimestamp != nil {
		s.removeResourceInfoMetric(obj)
	} else {
		s.updateResourceInfoMetric(obj)
	}

	return result, nil
}

// writeThrough sends a copy, so the server's response never lands on the object being reconciled
// and discards what this pass resolved.
func (s *Synchronizer[T, P]) writeThrough(obj T, write func(client.Object) error) error {
	shadow := obj.DeepCopyObject().(client.Object)
	if err := write(shadow); err != nil {
		return err
	}
	obj.SetResourceVersion(shadow.GetResourceVersion())
	obj.SetGeneration(shadow.GetGeneration())
	return nil
}

// Status has its own subresource and is never carried by the write this gates.
func changedIgnoringStatus(obj, original client.Object) (bool, error) {
	withoutStatus := func(o client.Object) (map[string]any, error) {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		delete(content, "status")
		return content, err
	}

	desired, err := withoutStatus(obj)
	if err != nil {
		return false, err
	}
	read, err := withoutStatus(original)
	if err != nil {
		return false, err
	}
	return !equality.Semantic.DeepEqual(desired, read), nil
}

// A conflict on the closing write means something outside this reconcile wrote the object, not that
// the status in hand is obsolete.
func (s *Synchronizer[T, P]) retryStatusUpdate(ctx context.Context, obj T) error {
	current := s.reconciler.New()
	if err := s.client.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
		return err
	}

	if current.GetUID() != obj.GetUID() {
		return nil
	}

	obj.SetResourceVersion(current.GetResourceVersion())
	return s.writeThrough(obj, func(shadow client.Object) error {
		return s.client.Status().Update(ctx, shadow)
	})
}

func (s *Synchronizer[T, P]) deferredStatusUpdateIsStale(ctx context.Context, obj T, err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	current := s.reconciler.New()
	if getErr := s.client.Get(ctx, client.ObjectKeyFromObject(obj), current); getErr != nil {
		return apierrors.IsNotFound(getErr)
	}
	return current.GetUID() != obj.GetUID()
}

func (s *Synchronizer[T, P]) PerformActions(ctx context.Context, actions []action.Action) (ctrl.Result, error) {
	for _, a := range actions {
		err := a.Do(ctx, s.client, s.scheme, s.ownerManager)
		if err != nil {
			obj := a.GetObject()
			desc := fmt.Sprintf("%s:%s/%s", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetNamespace(), obj.GetName())
			err = fmt.Errorf("failed to perform action %T on object %s: %w", a, desc, err)
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

func (s *Synchronizer[T, P]) updateResourceInfoMetric(obj T) {
	// Remove existing series first to prevent stale labels (e.g., old phase values)
	metrics.RemoveResourceInfo(metrics.ResourceLabels{
		ResourceType: s.reconciler.Name(),
		Namespace:    obj.GetNamespace(),
		Name:         obj.GetName(),
	})

	labels := metrics.ResourceLabels{
		ResourceType: s.reconciler.Name(),
		Namespace:    obj.GetNamespace(),
		Name:         obj.GetName(),
		Phase:        obj.GetStatus().GetReconcilePhase(),
	}

	if labeler, ok := any(s.reconciler).(reconciler.MetricsLabeler[T]); ok {
		extra := labeler.MetricsLabels(obj)
		if v, exists := extra["major_version"]; exists {
			labels.MajorVersion = v
		}
		if v, exists := extra["high_availability"]; exists {
			labels.HighAvailability = v
		}
	}

	metrics.SetResourceInfo(labels)
}

func (s *Synchronizer[T, P]) removeResourceInfoMetric(obj T) {
	metrics.RemoveResourceInfo(metrics.ResourceLabels{
		ResourceType: s.reconciler.Name(),
		Namespace:    obj.GetNamespace(),
		Name:         obj.GetName(),
	})
}

// SetupWithManager sets up the controller with the Manager.
func (s *Synchronizer[T, P]) SetupWithManager(mgr ctrl.Manager) error {
	logger := mgr.GetLogger().WithName(s.reconciler.Name())
	opts := controller.Options{
		ReconciliationTimeout: 60 * time.Second,
	}

	if indexer, ok := any(s.reconciler).(reconciler.FieldIndexer); ok {
		for _, index := range indexer.Indexes() {
			if err := mgr.GetFieldIndexer().IndexField(context.Background(), index.Object, index.Field, index.ExtractValue); err != nil {
				return fmt.Errorf("indexing %T by %q: %w", index.Object, index.Field, err)
			}
		}
	}

	bldr := ctrl.NewControllerManagedBy(mgr).
		For(s.reconciler.New(), builder.WithPredicates(defaultEventFilter(mgr.GetScheme(), s.reconciler.New()))).
		WithOptions(opts).
		Named(s.reconciler.Name())

	for _, t := range s.reconciler.OwnedTypes() {
		bldr = bldr.Owns(t.Type, builder.WithPredicates(ownedTypesEventFilter(t.AdditionalPredicate)))
	}

	for _, t := range s.reconciler.AdditionalTypes() {
		if !s.isCRDAvailable(mgr, t) {
			gvks, _, _ := s.scheme.ObjectKinds(t)
			logger.Info("skipping watch for unavailable CRD (will not reconcile this type until restart)", "gvk", gvks)
			continue
		}
		bldr = bldr.Watches(t,
			handler.EnqueueRequestsFromMapFunc(additionalTypesEnqueueFilter(mgr, s.ownerManager)),
			builder.WithPredicates(defaultEventFilter(mgr.GetScheme(), s.reconciler.New())),
		)
	}

	if watcher, ok := any(s.reconciler).(reconciler.RelationshipWatcher); ok {
		for _, watch := range watcher.RelationshipWatches() {
			if !s.isCRDAvailable(mgr, watch.Type) {
				gvks, _, _ := s.scheme.ObjectKinds(watch.Type)
				logger.Info("skipping watch for unavailable CRD (will not reconcile this type until restart)", "gvk", gvks)
				continue
			}
			bldr = bldr.Watches(watch.Type,
				handler.EnqueueRequestsFromMapFunc(relationshipEnqueueFilter(mgr, watch.Map)),
				builder.WithPredicates(watch.Predicate),
			)
		}
	}
	return bldr.Complete(s)
}

// isCRDAvailable checks whether the API server knows about the given type's GVK.
func (s *Synchronizer[T, P]) isCRDAvailable(mgr ctrl.Manager, obj client.Object) bool {
	gvks, _, err := s.scheme.ObjectKinds(obj)
	if err != nil || len(gvks) == 0 {
		return false
	}
	gvk := gvks[0]
	_, err = mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	return !meta.IsNoMatchError(err)
}

func (s *Synchronizer[T, P]) UpdatingOwnership(actions []action.Action, relatedObjects reconciler.RelatedObjects) {
	// Add owner annotation to referenced objects
	for _, a := range actions {
		if durable, ok := a.(interface{ SkipOwnership() bool }); ok && durable.SkipOwnership() {
			continue
		}
		obj := a.GetObject()
		existing := relatedObjects.GetMatching(obj)
		if existing != nil {
			// Copy owner annotation from existing object
			ownerReferences := s.ownerManager.GetOwnerAnnotations(existing)
			s.ownerManager.SetOwnerAnnotations(obj, ownerReferences)
			// Copy finalizers from existing object
			finalizers := existing.GetFinalizers()
			obj.SetFinalizers(finalizers)
		}
		s.ownerManager.AddOwnerAnnotation(obj, a.GetOwner())
	}
}

func (s *Synchronizer[T, P]) DetectUnreferenced(ctx context.Context, owner T, actions []action.Action) ([]action.Action, error) {
	if policy, ok := any(s.reconciler).(reconciler.PruningPolicy); ok && !policy.PruneUnreferenced() {
		return actions, nil
	}
	// TODO: can this be replaced with ApplySets?
	//  https://github.com/kubernetes/enhancements/tree/master/keps/sig-cli/3659-kubectl-apply-prune
	//  https://github.com/kubernetes-sigs/kro/blob/37ab9d6e3d1dc46bf9e7585238745462b4ab153b/pkg/applyset/applyset.go#L15-L20

	// List all resources of owned or additional types
	// Filter unrelated resources (owner annotation / owner reference)
	allResources := make([]client.Object, 0)
	for gvk, t := range s.relevantListTypes {
		list := reflect.New(t).Interface().(client.ObjectList)
		list.GetObjectKind().SetGroupVersionKind(gvk)
		err := s.listRelevant(ctx, gvk, list, owner)
		if err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("unable to list %s: %w", t, err)
		}
		err = meta.EachListItem(list, func(obj runtime.Object) error {
			if cObj, ok := obj.(client.Object); ok {
				if source, ok := cObj.(*unstructured.Unstructured); ok {
					source.SetGroupVersionKind(gvk.GroupVersion().WithKind(strings.TrimSuffix(gvk.Kind, "List")))
				}
				if s.ownerManager.HasOwnerAnnotation(cObj, owner) {
					allResources = append(allResources, cObj)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to extract items from list: %w", err)
		}
	}

	// Filter resources referenced by already existing actions
	keep := func(existing client.Object) bool {
		for _, a := range actions {
			// TODO: this should check GVK instead of just the Go type
			//  This code is originally from Naiserator which justifies the use of Go types:
			//  https://github.com/nais/naiserator/blob/24be6dea44da7c29e9bf729334eec5afe8c2d593/pkg/synchronizer/synchronizer.go#L425-L427
			obj := a.GetObject()
			if reflect.TypeOf(obj) == reflect.TypeOf(existing) {
				if obj.GetName() == existing.GetName() && obj.GetNamespace() == existing.GetNamespace() {
					return true
				}
			}
		}
		return false
	}
	unreferenced := make([]client.Object, 0)
	for _, existing := range allResources {
		if !keep(existing) {
			unreferenced = append(unreferenced, existing)
		}
	}

	// Remove owner annotation on shared resources, delete if last owner
	for _, existing := range unreferenced {
		actions = append(actions, action.Unclaim(existing, owner, func(obj client.Object, _ *runtime.Scheme) []meta_v1.Condition { return nil }, s.recorder))
	}

	return actions, nil
}

func (s *Synchronizer[T, P]) findRelatedObjects(ctx context.Context, owner client.Object) (reconciler.RelatedObjects, error) {
	// List all resources of owned or additional types in the target namespace
	// Possible future improvement: Add app.kubernetes.io/managed-by label to all managed resources and filter to only care about those
	related := relatedobjectsmap.NewRelatedObjectsMap(s.scheme)
	for gvk, t := range s.relevantListTypes {
		list := reflect.New(t).Interface().(client.ObjectList)
		list.GetObjectKind().SetGroupVersionKind(gvk)
		err := s.listRelevant(ctx, gvk, list, owner)
		if err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("unable to list %s: %w", t, err)
		}
		err = meta.EachListItem(list, func(obj runtime.Object) error {
			if cObj, ok := obj.(client.Object); ok {
				if source, ok := cObj.(*unstructured.Unstructured); ok {
					source.SetGroupVersionKind(gvk.GroupVersion().WithKind(strings.TrimSuffix(gvk.Kind, "List")))
				}
				related.Insert(cObj)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to extract items from list: %w", err)
		}
	}
	return related, nil
}

type GenerationChangedPredicate struct {
	predicate.TypedFuncs[client.Object]
	Scheme   *runtime.Scheme
	MainKind string
}

// Update allows events for secondary kinds while only accepting generational changes for main kind
func (p GenerationChangedPredicate) Update(e event.TypedUpdateEvent[client.Object]) bool {
	if isNil(e.ObjectOld) {
		return false
	}
	if isNil(e.ObjectNew) {
		return false
	}

	objKind := findKind(e.ObjectNew, p.Scheme)
	if objKind != p.MainKind {
		return true
	}

	return e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration()
}

func ownedTypesEventFilter(additionalPredicates predicate.Predicate) predicate.Predicate {
	base := predicate.GenerationChangedPredicate{}
	if additionalPredicates != nil {
		return predicate.Or(
			base,
			additionalPredicates,
		)
	}

	return base
}

func defaultEventFilter(scheme *runtime.Scheme, obj client.Object) predicate.Predicate {
	return predicate.Or(
		GenerationChangedPredicate{
			Scheme:   scheme,
			MainKind: findKind(obj, scheme),
		},
		predicate.AnnotationChangedPredicate{},
		predicate.LabelChangedPredicate{},
	)
}

func relationshipEnqueueFilter(mgr ctrl.Manager, mapper reconciler.RelationshipMapFunc) handler.MapFunc {
	return func(ctx context.Context, object client.Object) []reconcile.Request {
		requests, err := mapper(ctx, mgr.GetClient(), object)
		if err != nil {
			mgr.GetLogger().Error(err, "unable to map relationship watch event")
			return nil
		}
		return requests
	}
}

func additionalTypesEnqueueFilter(mgr ctrl.Manager, ownerManager ownership.OwnerManager) handler.MapFunc {
	return func(ctx context.Context, object client.Object) []reconcile.Request {
		requests := make([]reconcile.Request, 0)
		for _, ownerReference := range ownerManager.GetOwnerAnnotations(object) {
			name, err := ownership.ParseOwnerAnnotation(ownerReference)
			if err != nil {
				mgr.GetLogger().Error(err, "unable to parse owner")
				continue
			}
			gvkForObject, err := apiutil.GVKForObject(object, mgr.GetScheme())
			if err != nil {
				mgr.GetLogger().Error(err, "unable to look up GVK for triggering object")
			}
			causeDescriptor := struct {
				GVK  schema.GroupVersionKind
				Name types.NamespacedName
			}{
				GVK:  gvkForObject,
				Name: client.ObjectKeyFromObject(object),
			}
			mgr.GetLogger().Info("Reconcile triggered", "cause", causeDescriptor, "target", name)
			requests = append(requests, reconcile.Request{
				NamespacedName: name,
			})
		}
		return requests
	}
}

func findKind(obj client.Object, scheme *runtime.Scheme) string {
	gvks, _, err := scheme.ObjectKinds(obj)
	if err != nil {
		return ""
	}

	for _, gvk := range gvks {
		if gvk.Kind != "" {
			return gvk.Kind
		}
	}

	return ""
}

func isNil(arg any) bool {
	if v := reflect.ValueOf(arg); !v.IsValid() || ((v.Kind() == reflect.Pointer ||
		v.Kind() == reflect.Interface ||
		v.Kind() == reflect.Slice ||
		v.Kind() == reflect.Map ||
		v.Kind() == reflect.Chan ||
		v.Kind() == reflect.Func) && v.IsNil()) {
		return true
	}
	return false
}
