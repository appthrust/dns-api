package endpointrecordset

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	gatewayendpoint "github.com/appthrust/dns-api/internal/go/apps/gatewayendpoint/controllers/gateway"
	dnsv1alpha1 "github.com/appthrust/dns-api/pkg/go/api/dns/v1alpha1"
	endpointv1alpha1 "github.com/appthrust/dns-api/pkg/go/api/endpoint/v1alpha1"
	route53v1alpha1 "github.com/appthrust/dns-api/pkg/go/api/route53/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestPreferredRecordTypeForEndpointRecordSet(t *testing.T) {
	recordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			route53RecordTypeAnnotation: "cname",
		}},
	}
	got, err := preferredRecordTypeForEndpointRecordSet(recordSet)
	if err != nil || got != endpointv1alpha1.EndpointRecordSetTypeCNAME {
		t.Fatalf("preferred record type = (%q, %v)", got, err)
	}
	recordSet.Annotations[route53RecordTypeAnnotation] = "A"
	if _, err := preferredRecordTypeForEndpointRecordSet(recordSet); err == nil {
		t.Fatal("unsupported preferred record type was accepted")
	}
}

func TestEndpointRecordSetApexWildcardAliasLifecycleSurvivesControllerRestart(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := endpointv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add endpoint scheme: %v", err)
	}
	if err := dnsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add dns scheme: %v", err)
	}
	endpointRecordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "allocation-system", Name: "reo"},
		Spec: endpointv1alpha1.EndpointRecordSetSpec{
			Hostnames: []string{"reo.appthrust.app", "*.reo.appthrust.app"},
			Targets:   []endpointv1alpha1.EndpointTarget{{Type: endpointv1alpha1.EndpointTargetTypeHostname, Value: "k8s-public-123456.ap-northeast-1.elb.amazonaws.com"}},
		},
	}
	zone := &dnsv1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform-root-dns", Name: "appthrust-app"},
		Spec: dnsv1alpha1.ZoneSpec{
			DomainName: "appthrust.app",
			Provider:   route53v1alpha1.ProviderRef,
			AllowedRecordSets: []dnsv1alpha1.AllowedRecordSet{{
				Namespaces: dnsv1alpha1.AllowedRecordSetNamespaces{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"appthrust.io/dns-writer": "organization-endpoints"}}},
				Records: []dnsv1alpha1.AllowedRecord{{
					Name:  dnsv1alpha1.RecordNamePolicy{Pattern: `(reo|\*\.reo)`},
					Types: []dnsv1alpha1.RecordType{dnsv1alpha1.RecordTypeA, dnsv1alpha1.RecordTypeAAAA},
				}},
			}},
		},
	}
	capability := &endpointv1alpha1.EndpointProviderCapability{
		ObjectMeta: metav1.ObjectMeta{Name: "route53-v1alpha1"},
		Spec: endpointv1alpha1.EndpointProviderCapabilitySpec{
			Provider: route53v1alpha1.ProviderRef,
			Conversion: endpointv1alpha1.EndpointRecordSetConversionAPI{
				Group: "endpoint.route53.dns.appthrust.io", Resource: "endpointrecordsetconversions",
			},
		},
	}
	writerNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "organization-endpoints", Labels: map[string]string{"appthrust.io/dns-writer": "organization-endpoints"}}}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&endpointv1alpha1.EndpointRecordSet{}, &dnsv1alpha1.RecordSet{}).
		WithObjects(endpointRecordSet, zone, capability, writerNamespace).
		Build()
	conversion := func(_ context.Context, _ *endpointv1alpha1.EndpointProviderCapability, input endpointv1alpha1.EndpointRecordSetConversionInput) ([]endpointv1alpha1.RecordSetSpecFragment, string, error) {
		options := runtime.RawExtension{Raw: []byte(`{"alias":{"dnsName":"dualstack.k8s-public-123456.ap-northeast-1.elb.amazonaws.com.","hostedZoneID":"Z14GRHDCWA56QT","evaluateTargetHealth":true}}`)}
		return []endpointv1alpha1.RecordSetSpecFragment{
			{Type: endpointv1alpha1.EndpointRecordSetTypeA, Name: input.Name, Options: options},
			{Type: endpointv1alpha1.EndpointRecordSetTypeAAAA, Name: input.Name, Options: options},
		}, "", nil
	}
	reconcile := func(reconciler *Reconciler) {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrlRequest(endpointRecordSet)); err != nil {
			t.Fatalf("reconcile EndpointRecordSet: %v", err)
		}
	}
	reconciler := &Reconciler{Client: k8sClient, Scheme: scheme, RecordSetNamespace: writerNamespace.Name, conversionFunc: conversion}
	reconcile(reconciler) // establish lifecycle ownership before creating children
	reconcile(reconciler) // create apex and wildcard A/AAAA children

	var generated dnsv1alpha1.RecordSetList
	if err := k8sClient.List(ctx, &generated, client.InNamespace(writerNamespace.Name)); err != nil {
		t.Fatalf("list generated RecordSets: %v", err)
	}
	if len(generated.Items) != 4 {
		t.Fatalf("generated RecordSets = %d, want apex/wildcard A/AAAA", len(generated.Items))
	}
	wantNames := map[string]bool{"reo/A": false, "reo/AAAA": false, "*.reo/A": false, "*.reo/AAAA": false}
	for index := range generated.Items {
		item := &generated.Items[index]
		key := item.Spec.Name + "/" + string(item.Spec.Type)
		if _, ok := wantNames[key]; !ok {
			t.Fatalf("unexpected generated RecordSet %s", key)
		}
		wantNames[key] = true
		if item.Generation == 0 {
			item.Generation = 1 // fake client does not apply apiserver generation defaults
			if err := k8sClient.Update(ctx, item); err != nil {
				t.Fatalf("set generated RecordSet generation: %v", err)
			}
		}
		item.Status.ObservedGeneration = item.Generation
		item.Status.Conditions = []metav1.Condition{
			{Type: string(dnsv1alpha1.ConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: item.Generation, Reason: "Accepted"},
			{Type: string(dnsv1alpha1.ConditionProgrammed), Status: metav1.ConditionTrue, ObservedGeneration: item.Generation, Reason: "Programmed"},
		}
		if err := k8sClient.Status().Update(ctx, item); err != nil {
			t.Fatalf("set generated RecordSet status: %v", err)
		}
	}
	for key, found := range wantNames {
		if !found {
			t.Fatalf("generated RecordSet %s was not created", key)
		}
	}

	// A fresh reconciler represents a controller restart over persisted children.
	restarted := &Reconciler{Client: k8sClient, Scheme: scheme, RecordSetNamespace: writerNamespace.Name, conversionFunc: conversion}
	reconcile(restarted)
	var got endpointv1alpha1.EndpointRecordSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &got); err != nil {
		t.Fatalf("get reconciled EndpointRecordSet: %v", err)
	}
	assertEndpointCondition(t, got.Status.Conditions, "Accepted", metav1.ConditionTrue, got.Generation)
	assertEndpointCondition(t, got.Status.Conditions, "Programmed", metav1.ConditionTrue, got.Generation)
	assertEndpointCondition(t, got.Status.Conditions, "Ready", metav1.ConditionTrue, got.Generation)

	// The same ELB is now reported as IPv4-only, without an ERS spec change.
	// Update the existing A children and prune only their AAAA siblings.
	restarted.conversionFunc = func(_ context.Context, _ *endpointv1alpha1.EndpointProviderCapability, input endpointv1alpha1.EndpointRecordSetConversionInput) ([]endpointv1alpha1.RecordSetSpecFragment, string, error) {
		options := runtime.RawExtension{Raw: []byte(`{"alias":{"dnsName":"k8s-public-123456.ap-northeast-1.elb.amazonaws.com.","hostedZoneID":"Z14GRHDCWA56QT","evaluateTargetHealth":true}}`)}
		return []endpointv1alpha1.RecordSetSpecFragment{{Type: endpointv1alpha1.EndpointRecordSetTypeA, Name: input.Name, Options: options}}, "", nil
	}
	reconcile(restarted)
	for _, previous := range generated.Items {
		var child dnsv1alpha1.RecordSet
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&previous), &child)
		if previous.Spec.Type == dnsv1alpha1.RecordTypeAAAA {
			if !apierrors.IsNotFound(err) {
				t.Fatalf("obsolete AAAA %s: want NotFound, got %v", previous.Name, err)
			}
			continue
		}
		if err != nil || child.Spec.Type != dnsv1alpha1.RecordTypeA || strings.Contains(string(child.Spec.Options.Raw), "dualstack.") {
			t.Fatalf("A child %s not updated: %#v, err=%v", previous.Name, child.Spec, err)
		}
	}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &got); err != nil {
		t.Fatal(err)
	}

	if err := k8sClient.Delete(ctx, &got); err != nil {
		t.Fatalf("delete EndpointRecordSet: %v", err)
	}
	reconcile(restarted)
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &got); !apierrors.IsNotFound(err) {
		t.Fatalf("EndpointRecordSet get after terminal child deletion = %v, want NotFound", err)
	}
	generated = dnsv1alpha1.RecordSetList{}
	if err := k8sClient.List(ctx, &generated, client.InNamespace(writerNamespace.Name)); err != nil {
		t.Fatalf("list generated RecordSets after deletion: %v", err)
	}
	if len(generated.Items) != 0 {
		t.Fatalf("generated RecordSets after deletion = %d, want 0", len(generated.Items))
	}
}

func TestSortedZonesUsesLongestSuffix(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := dnsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add dns scheme: %v", err)
	}
	parent := &dnsv1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Namespace: "dns", Name: "parent"}, Spec: dnsv1alpha1.ZoneSpec{DomainName: "appthrust.app"}}
	organization := &dnsv1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Namespace: "dns", Name: "organization"}, Spec: dnsv1alpha1.ZoneSpec{DomainName: "reo.appthrust.app"}}
	reconciler := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, organization).Build()}

	zones, err := reconciler.sortedZones(ctx, "api.reo.appthrust.app")
	if err != nil {
		t.Fatalf("sortedZones: %v", err)
	}
	if len(zones) != 2 || zones[0].Name != organization.Name || zones[1].Name != parent.Name {
		t.Fatalf("sorted zones = %#v, want organization before parent", zones)
	}
}

func ctrlRequest(object client.Object) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(object)}
}

func TestSetAggregateConditionsRequiresEveryChildConditionToBeCurrent(t *testing.T) {
	status := endpointv1alpha1.EndpointRecordSetStatus{
		GeneratedRecordSetCount: 2,
		Conditions:              []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionTrue, ObservedGeneration: 7, Reason: "Resolved"}},
		Hostnames: []endpointv1alpha1.EndpointRecordSetHostnameStatus{{
			Hostname: "reo.appthrust.app",
			RecordSets: []endpointv1alpha1.EndpointRecordSetGeneratedRecordSetStatus{
				readyGeneratedRecordSetStatus("apex", 3),
				readyGeneratedRecordSetStatus("wildcard", 4),
			},
		}},
	}

	setAggregateConditions(&status, 7)
	assertEndpointCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, 7)
	assertEndpointCondition(t, status.Conditions, "Programmed", metav1.ConditionTrue, 7)
	assertEndpointCondition(t, status.Conditions, "Ready", metav1.ConditionTrue, 7)

	status.Hostnames[0].RecordSets[1].Conditions[1].ObservedGeneration = 3
	setAggregateConditions(&status, 7)
	assertEndpointCondition(t, status.Conditions, "Programmed", metav1.ConditionFalse, 7)
	assertEndpointCondition(t, status.Conditions, "Ready", metav1.ConditionFalse, 7)

	status.Hostnames[0].RecordSets[1] = readyGeneratedRecordSetStatus("wildcard", 4)
	status.Hostnames[0].RecordSets[1].ObservedGeneration = 3
	setAggregateConditions(&status, 7)
	assertEndpointCondition(t, status.Conditions, "Accepted", metav1.ConditionFalse, 7)
	assertEndpointCondition(t, status.Conditions, "Programmed", metav1.ConditionFalse, 7)
	assertEndpointCondition(t, status.Conditions, "Ready", metav1.ConditionFalse, 7)
}

func TestSetAggregateConditionsDoesNotTreatEmptyChildrenAsReady(t *testing.T) {
	status := endpointv1alpha1.EndpointRecordSetStatus{
		Conditions: []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "Resolved"}},
	}

	setAggregateConditions(&status, 2)
	assertEndpointCondition(t, status.Conditions, "Accepted", metav1.ConditionFalse, 2)
	assertEndpointCondition(t, status.Conditions, "Programmed", metav1.ConditionFalse, 2)
	assertEndpointCondition(t, status.Conditions, "Ready", metav1.ConditionFalse, 2)
}

func TestReconcileDeletionRetainsFinalizerUntilGeneratedRecordSetsAreGone(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := endpointv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add endpoint scheme: %v", err)
	}
	if err := dnsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add dns scheme: %v", err)
	}
	endpointRecordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dns-system", Name: "reo", Finalizers: []string{generatedRecordSetsFinalizer}},
	}
	generated := &dnsv1alpha1.RecordSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "dns-system",
			Name:       "reo-apex",
			Finalizers: []string{"dns.appthrust.io/provider-cleanup"},
			Labels: map[string]string{
				managedByLabel:                           managedByValue,
				generatedLabelEndpointRecordSetNamespace: endpointRecordSet.Namespace,
				generatedLabelEndpointRecordSetName:      endpointRecordSet.Name,
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(endpointRecordSet).WithObjects(endpointRecordSet, generated).Build()
	reconciler := &Reconciler{Client: k8sClient, Scheme: scheme, RecordSetNamespace: "dns-system"}

	if err := k8sClient.Delete(ctx, endpointRecordSet); err != nil {
		t.Fatalf("delete EndpointRecordSet: %v", err)
	}
	var deleting endpointv1alpha1.EndpointRecordSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &deleting); err != nil {
		t.Fatalf("get deleting EndpointRecordSet: %v", err)
	}
	if err := reconciler.reconcileDeletion(ctx, &deleting, "dns-system"); err != nil {
		t.Fatalf("reconcile deletion with child: %v", err)
	}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &deleting); err != nil {
		t.Fatalf("get retained EndpointRecordSet: %v", err)
	}
	if !slices.Contains(deleting.Finalizers, generatedRecordSetsFinalizer) {
		t.Fatal("generated RecordSet finalizer was removed before child terminal deletion")
	}

	var deletingChild dnsv1alpha1.RecordSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(generated), &deletingChild); err != nil {
		t.Fatalf("get deleting child: %v", err)
	}
	deletingChild.Finalizers = nil
	if err := k8sClient.Update(ctx, &deletingChild); err != nil {
		t.Fatalf("remove child finalizer: %v", err)
	}
	if err := reconciler.reconcileDeletion(ctx, &deleting, "dns-system"); err != nil {
		t.Fatalf("reconcile deletion after child removal: %v", err)
	}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &deleting); err == nil {
		t.Fatal("EndpointRecordSet still exists after generated children reached terminal deletion")
	}
}

func readyGeneratedRecordSetStatus(name string, generation int64) endpointv1alpha1.EndpointRecordSetGeneratedRecordSetStatus {
	return endpointv1alpha1.EndpointRecordSetGeneratedRecordSetStatus{
		Ref:                dnsv1alpha1.ObjectReference{Namespace: "dns-system", Name: name},
		Generation:         generation,
		ObservedGeneration: generation,
		Conditions: []metav1.Condition{
			{Type: string(dnsv1alpha1.ConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: generation, Reason: "Accepted"},
			{Type: string(dnsv1alpha1.ConditionProgrammed), Status: metav1.ConditionTrue, ObservedGeneration: generation, Reason: "Programmed"},
		},
	}
}

func assertEndpointCondition(t *testing.T, conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, generation int64) {
	t.Helper()
	for _, condition := range conditions {
		if condition.Type == conditionType {
			if condition.Status != status || condition.ObservedGeneration != generation {
				t.Fatalf("condition %s = (%s, generation %d), want (%s, generation %d)", conditionType, condition.Status, condition.ObservedGeneration, status, generation)
			}
			return
		}
	}
	t.Fatalf("condition %s not found", conditionType)
}

func TestRecordSetFromFragmentAddsRoute53AdoptionWhenZoneOptedIn(t *testing.T) {
	reconciler := &Reconciler{}
	endpointRecordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gateway-system", Name: "public"},
	}
	zone := &dnsv1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "dns-system",
			Name:      "appthrust-dev",
			Annotations: map[string]string{
				route53RecordSetAdoptionAnnotation: "enabled",
			},
		},
		Spec: dnsv1alpha1.ZoneSpec{
			DomainName: "appthrust.dev",
			Provider:   route53v1alpha1.ProviderRef,
		},
	}

	recordSet := reconciler.recordSetFromFragment(context.Background(), endpointRecordSet, "dns-system", zone, endpointv1alpha1.RecordSetSpecFragment{
		Type: endpointv1alpha1.EndpointRecordSetTypeA,
		Name: "dashboard",
	})

	var adoption map[string]bool
	if err := json.Unmarshal(recordSet.Spec.Adoption.Raw, &adoption); err != nil {
		t.Fatalf("unmarshal adoption: %v", err)
	}
	if !adoption["enabled"] {
		t.Fatalf("adoption = %#v, want enabled", adoption)
	}
}

func TestRecordSetFromFragmentDoesNotAddRoute53AdoptionByDefault(t *testing.T) {
	reconciler := &Reconciler{}
	endpointRecordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gateway-system", Name: "public"},
	}
	zone := &dnsv1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dns-system", Name: "appthrust-dev"},
		Spec: dnsv1alpha1.ZoneSpec{
			DomainName: "appthrust.dev",
			Provider:   route53v1alpha1.ProviderRef,
		},
	}

	recordSet := reconciler.recordSetFromFragment(context.Background(), endpointRecordSet, "dns-system", zone, endpointv1alpha1.RecordSetSpecFragment{
		Type: endpointv1alpha1.EndpointRecordSetTypeA,
		Name: "dashboard",
	})

	if len(recordSet.Spec.Adoption.Raw) != 0 {
		t.Fatalf("adoption = %s, want empty", string(recordSet.Spec.Adoption.Raw))
	}
}

func TestGeneratedRecordSetName(t *testing.T) {
	tests := []struct {
		name       string
		owner      string
		recordName string
		recordType endpointv1alpha1.EndpointRecordSetType
		want       string
	}{
		{name: "label", owner: "public", recordName: "www", recordType: endpointv1alpha1.EndpointRecordSetTypeA, want: "public-www-a-4c284ea940"},
		{name: "nested", owner: "public", recordName: "api.internal", recordType: endpointv1alpha1.EndpointRecordSetTypeAAAA, want: "public-api-internal-aaaa-3903e6c58c"},
		{name: "wildcard", owner: "public", recordName: "*", recordType: endpointv1alpha1.EndpointRecordSetTypeA, want: "public-wildcard-a-379c4b55a2"},
		{name: "nested wildcard", owner: "public", recordName: "*.apps", recordType: endpointv1alpha1.EndpointRecordSetTypeAAAA, want: "public-wildcard-apps-aaaa-bab63404ff"},
		{name: "cname", owner: "public", recordName: "www", recordType: endpointv1alpha1.EndpointRecordSetTypeCNAME, want: "public-www-cname-4c284ea940"},
		{name: "truncated", owner: strings.Repeat("p", 60), recordName: "www", recordType: endpointv1alpha1.EndpointRecordSetTypeAAAA, want: "ppppppppppppppppppppppppppppppppppppppppppppppp-aaaa-e79d9d74a0"},
		{name: "literal apex label", owner: "public", recordName: "apex", recordType: endpointv1alpha1.EndpointRecordSetTypeA, want: "public-apex-a-d3c414a2da"},
		{name: "apex A", owner: "public", recordName: "@", recordType: endpointv1alpha1.EndpointRecordSetTypeA, want: "public-apex-a-2d5c4cca15"},
		{name: "apex AAAA", owner: "public", recordName: "@", recordType: endpointv1alpha1.EndpointRecordSetTypeAAAA, want: "public-apex-aaaa-2d5c4cca15"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := generatedRecordSetName("gateway-system", tt.owner, "dns-system", "example-com", tt.recordName, tt.recordType)
			if got != tt.want {
				t.Errorf("generated name = %q, want %q", got, tt.want)
			}
			if problems := validation.IsDNS1123Subdomain(got); len(problems) != 0 {
				t.Errorf("generated name %q is invalid: %v", got, problems)
			}
			if len(got) > 63 {
				t.Errorf("generated name length = %d, want at most 63", len(got))
			}
		})
	}
}

func TestReconcileIsolatesInvalidRecordSetName(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := endpointv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add endpoint scheme: %v", err)
	}
	if err := dnsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add dns scheme: %v", err)
	}
	endpointRecordSet := &endpointv1alpha1.EndpointRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dns-system", Name: "public", Generation: 7, Finalizers: []string{generatedRecordSetsFinalizer}},
		Spec: endpointv1alpha1.EndpointRecordSetSpec{
			Hostnames: []string{"_invalid.example.com", "www.example.com"},
			Targets:   []endpointv1alpha1.EndpointTarget{{Type: endpointv1alpha1.EndpointTargetTypeIPAddress, Value: "192.0.2.1"}},
		},
	}
	zone := &dnsv1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dns-system", Name: "example-com"},
		Spec:       dnsv1alpha1.ZoneSpec{DomainName: "example.com", Provider: route53v1alpha1.ProviderRef},
	}
	capability := &endpointv1alpha1.EndpointProviderCapability{
		ObjectMeta: metav1.ObjectMeta{Name: "route53-v1alpha1"},
		Spec:       endpointv1alpha1.EndpointProviderCapabilitySpec{Provider: route53v1alpha1.ProviderRef},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&endpointv1alpha1.EndpointRecordSet{}, &dnsv1alpha1.RecordSet{}).
		WithObjects(endpointRecordSet, zone, capability).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				// The fake client does not enforce Kubernetes object-name admission.
				if _, ok := object.(*dnsv1alpha1.RecordSet); ok {
					if problems := validation.IsDNS1123Subdomain(object.GetName()); len(problems) != 0 {
						return apierrors.NewInvalid(dnsv1alpha1.Kind("RecordSet"), object.GetName(), field.ErrorList{
							field.Invalid(field.NewPath("metadata", "name"), object.GetName(), strings.Join(problems, "; ")),
						})
					}
				}
				return c.Create(ctx, object, opts...)
			},
		}).
		Build()
	reconciler := &Reconciler{
		Client: k8sClient, Scheme: scheme,
		conversionFunc: func(_ context.Context, _ *endpointv1alpha1.EndpointProviderCapability, input endpointv1alpha1.EndpointRecordSetConversionInput) ([]endpointv1alpha1.RecordSetSpecFragment, string, error) {
			return []endpointv1alpha1.RecordSetSpecFragment{{
				Name: input.Name, Type: endpointv1alpha1.EndpointRecordSetTypeA,
				A: &dnsv1alpha1.ARecordSet{Addresses: []string{"192.0.2.1"}},
			}}, "", nil
		},
	}
	for range 2 {
		if _, err := reconciler.Reconcile(ctx, ctrlRequest(endpointRecordSet)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		var generated dnsv1alpha1.RecordSetList
		if err := k8sClient.List(ctx, &generated); err != nil {
			t.Fatalf("list generated RecordSets: %v", err)
		}
		if len(generated.Items) != 1 || generated.Items[0].Spec.Name != "www" || generated.Items[0].Spec.Type != dnsv1alpha1.RecordTypeA {
			t.Fatalf("generated RecordSets = %#v, want only www A", generated.Items)
		}
		var got endpointv1alpha1.EndpointRecordSet
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(endpointRecordSet), &got); err != nil {
			t.Fatalf("get EndpointRecordSet: %v", err)
		}
		if got.Status.HostnameCount != 2 || got.Status.GeneratedRecordSetCount != 1 {
			t.Fatalf("status counts = (%d, %d), want (2, 1)", got.Status.HostnameCount, got.Status.GeneratedRecordSetCount)
		}
		for _, hostname := range got.Status.Hostnames {
			condition := meta.FindStatusCondition(hostname.Conditions, "Resolved")
			if condition == nil {
				t.Fatalf("hostname %q has no Resolved condition", hostname.Hostname)
			}
			switch hostname.Hostname {
			case "_invalid.example.com":
				if condition.Status != metav1.ConditionFalse || condition.Reason != "InvalidRecordSetName" || len(hostname.RecordSets) != 0 {
					t.Fatalf("invalid hostname status = %#v", hostname)
				}
			case "www.example.com":
				if condition.Status != metav1.ConditionTrue || len(hostname.RecordSets) != 1 || hostname.RecordSets[0].Ref.Name != generated.Items[0].Name {
					t.Fatalf("valid hostname status = %#v", hostname)
				}
			default:
				t.Fatalf("unexpected hostname status %q", hostname.Hostname)
			}
		}
		assertEndpointCondition(t, got.Status.Conditions, "Resolved", metav1.ConditionFalse, 7)
		assertEndpointCondition(t, got.Status.Conditions, "Ready", metav1.ConditionFalse, 7)
	}
}

func TestGatewayHostnameChangesKeepUnchangedRecordSets(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, gatewayv1.Install, endpointv1alpha1.AddToScheme, dnsv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "project", Name: "public", UID: "gateway-uid", Generation: 1},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "fleet"},
		Status: gatewayv1.GatewayStatus{
			Addresses:  []gatewayv1.GatewayStatusAddress{{Value: "192.0.2.1"}},
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		},
	}
	newRoute := func(name string) *gatewayv1.HTTPRoute {
		host, section := gatewayv1.Hostname(name+".example.com"), gatewayv1.SectionName(name)
		gateway.Spec.Listeners = append(gateway.Spec.Listeners, gatewayv1.Listener{Name: section, Hostname: &host, Port: 80, Protocol: gatewayv1.HTTPProtocolType})
		ref := gatewayv1.ParentReference{Name: "public", SectionName: &section}
		return &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Namespace: gateway.Namespace, Name: name, UID: types.UID(name), Generation: 1},
			Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{host}},
			Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
				ParentRef: ref, ControllerName: "gateway.multicluster.appthrust.io/gateway-fleet-controller",
				Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			}}}},
		}
	}
	first, second, third := newRoute("first"), newRoute("second"), newRoute("third")
	zone := &dnsv1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dns", Name: "zone"},
		Spec: dnsv1alpha1.ZoneSpec{DomainName: "example.com", Provider: route53v1alpha1.ProviderRef,
			AllowedRecordSets: []dnsv1alpha1.AllowedRecordSet{{
				Namespaces: dnsv1alpha1.AllowedRecordSetNamespaces{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"writer": "true"}}},
				Records:    []dnsv1alpha1.AllowedRecord{{Name: dnsv1alpha1.RecordNamePolicy{Pattern: ".*"}, Types: []dnsv1alpha1.RecordType{dnsv1alpha1.RecordTypeA}}},
			}},
		},
	}
	capability := &endpointv1alpha1.EndpointProviderCapability{
		ObjectMeta: metav1.ObjectMeta{Name: "route53"}, Spec: endpointv1alpha1.EndpointProviderCapabilitySpec{Provider: route53v1alpha1.ProviderRef},
	}
	counts := map[string]int{}
	incarnation := 0
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(gateway, first, &endpointv1alpha1.EndpointRecordSet{}, &dnsv1alpha1.RecordSet{}).
		WithObjects(gateway, first, second, third, zone, capability,
			&dnsv1alpha1.Provider{ObjectMeta: metav1.ObjectMeta{Name: route53v1alpha1.ProviderRef.Name}, Spec: dnsv1alpha1.ProviderSpec{Versions: []dnsv1alpha1.ProviderVersion{{Name: route53v1alpha1.ProviderRef.Version}}}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "dns", Labels: map[string]string{"writer": "true"}}}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*endpointv1alpha1.EndpointRecordSet); ok {
					obj.SetUID("endpoint-uid")
					obj.SetGeneration(1)
				}
				if _, ok := obj.(*dnsv1alpha1.RecordSet); ok {
					counts["create"]++
					incarnation++
					obj.SetUID(types.UID(fmt.Sprintf("record-%d", incarnation)))
				}
				return cl.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if endpoint, ok := obj.(*endpointv1alpha1.EndpointRecordSet); ok {
					var old endpointv1alpha1.EndpointRecordSet
					if err := cl.Get(ctx, client.ObjectKeyFromObject(endpoint), &old); err != nil {
						return err
					}
					if !apiequality.Semantic.DeepEqual(old.Spec, endpoint.Spec) {
						endpoint.Generation++
					}
				}
				if _, ok := obj.(*dnsv1alpha1.RecordSet); ok {
					counts["update"]++
				}
				return cl.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*dnsv1alpha1.RecordSet); ok {
					counts["patch"]++
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*dnsv1alpha1.RecordSet); ok {
					counts["delete"]++
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
	source := &gatewayendpoint.Reconciler{Client: cl, EndpointRecordSetNamespace: "dns"}
	endpoint := &Reconciler{Client: cl, RecordSetNamespace: "dns", conversionFunc: func(_ context.Context, _ *endpointv1alpha1.EndpointProviderCapability, in endpointv1alpha1.EndpointRecordSetConversionInput) ([]endpointv1alpha1.RecordSetSpecFragment, string, error) {
		ttl := int32(60)
		return []endpointv1alpha1.RecordSetSpecFragment{{Name: in.Name, Type: endpointv1alpha1.EndpointRecordSetTypeA, TTL: &ttl, A: &dnsv1alpha1.ARecordSet{Addresses: []string{in.Targets[0].Value}}}}, "", nil
	}}
	reconcile := func(route *gatewayv1.HTTPRoute) {
		t.Helper()
		if _, err := source.Reconcile(ctx, ctrlRequest(route)); err != nil {
			t.Fatal(err)
		}
		var intents endpointv1alpha1.EndpointRecordSetList
		if err := cl.List(ctx, &intents); err != nil || len(intents.Items) != 1 {
			t.Fatalf("expected one Gateway intent, got %d: %v", len(intents.Items), err)
		}
		for range 2 {
			if _, err := endpoint.Reconcile(ctx, ctrlRequest(&intents.Items[0])); err != nil {
				t.Fatal(err)
			}
		}
	}
	snapshot := func() map[string]dnsv1alpha1.RecordSet {
		t.Helper()
		var records dnsv1alpha1.RecordSetList
		if err := cl.List(ctx, &records); err != nil {
			t.Fatal(err)
		}
		result := map[string]dnsv1alpha1.RecordSet{}
		for _, record := range records.Items {
			result[record.Spec.Name] = record
		}
		return result
	}
	assertRetained := func(before map[string]dnsv1alpha1.RecordSet, removed string, creates, deletes int) {
		t.Helper()
		after := snapshot()
		for name, old := range before {
			if name == removed {
				if _, found := after[name]; found {
					t.Fatalf("removed hostname %s still has a child", name)
				}
				continue
			}
			current, found := after[name]
			if !found || old.UID == "" || old.UID != current.UID || old.ResourceVersion != current.ResourceVersion || !apiequality.Semantic.DeepEqual(old, current) {
				t.Fatalf("unchanged hostname %s was rewritten or recreated: before=%+v after=%+v", name, old, current)
			}
		}
		if counts["create"] != creates || counts["delete"] != deletes || counts["update"] != 0 || counts["patch"] != 0 {
			t.Fatalf("RecordSet writes = %v, want creates=%d deletes=%d and no spec writes", counts, creates, deletes)
		}
		clear(counts)
	}
	reconcile(first)
	before := snapshot()
	if len(before) != 3 {
		t.Fatalf("initial records = %d, want 3", len(before))
	}
	clear(counts)

	// The new listener advances only the Gateway. Its old status is stale;
	// neither that nor a pending new route revokes the admitted siblings.
	added := newRoute("fourth")
	added.Status.Parents[0].Conditions[0].Status = metav1.ConditionUnknown
	gateway.Generation++
	if err := cl.Update(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(ctx, added); err != nil {
		t.Fatal(err)
	}
	reconcile(added)
	assertRetained(before, "", 0, 0)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(added), added); err != nil {
		t.Fatal(err)
	}
	added.Status.Parents[0].Conditions[0].Status = metav1.ConditionTrue
	if err := cl.Status().Update(ctx, added); err != nil {
		t.Fatal(err)
	}
	reconcile(added)
	assertRetained(before, "", 1, 0)
	before = snapshot()
	if len(before) != 4 {
		t.Fatalf("records after admission = %d, want 4", len(before))
	}
	if err := cl.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	gateway.Generation++
	gateway.Spec.Listeners = append(gateway.Spec.Listeners[:1], gateway.Spec.Listeners[2:]...)
	if err := cl.Update(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	reconcile(second)
	assertRetained(before, "second", 0, 1)
}
