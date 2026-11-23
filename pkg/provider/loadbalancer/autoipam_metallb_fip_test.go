/*
Copyright 2026 Nutanix, Inc

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package loadbalancer

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/nutanix-cloud-native/cloud-provider-nutanix/internal/constants"
	"github.com/nutanix-cloud-native/cloud-provider-nutanix/internal/testing/mock"
	"github.com/nutanix-cloud-native/cloud-provider-nutanix/pkg/provider/config"
	"github.com/nutanix-cloud-native/cloud-provider-nutanix/pkg/provider/interfaces"
)

func TestAutoIPAMMetalLBFIPWithoutAnnotationSkipsFIP(t *testing.T) {
	ctx := context.Background()
	prism := &countingFIPPrism{countingPrism: countingPrism{ip: "10.0.0.8"}}
	kube, dyn := newClients(lbService("default", "web", "uid-web"))
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("EnsureLoadBalancer: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v, want private VIP", status)
	}
	if prism.allocateCalls != 0 || prism.associateCalls != 0 {
		t.Fatalf("FIP API calls allocate=%d associate=%d, want 0", prism.allocateCalls, prism.associateCalls)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.FloatingIPExtIDAnnotation] != "" || got.Annotations[constants.FloatingIPAddressAnnotation] != "" {
		t.Fatalf("unexpected FIP annotations: %#v", got.Annotations)
	}
}

func TestAutoIPAMMetalLBFIPWithAnnotationAllocatesAndAssociates(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{constants.FloatingIPAnnotation: constants.FloatingIPAnnotationTrue}
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.9"},
		fipExtID:      "fip-1",
		fipAddress:    "203.0.113.10",
		vpcExtID:      "vpc-1",
	}
	associateOrder := make([]string, 0, 2)
	prism.onAllocate = func() {
		associateOrder = append(associateOrder, "allocate")
	}
	kube, dyn := newClients(svc)
	prism.onAssociate = func() {
		associateOrder = append(associateOrder, "associate")
		got := mustGetService(t, kube, "default", "web")
		if got.Annotations[constants.FloatingIPExtIDAnnotation] != "fip-1" {
			t.Fatal("floating-ip-ext-id was not persisted before Associate")
		}
		if got.Annotations[constants.LoadBalancerIPAnnotation] != "10.0.0.9" {
			t.Fatal("private VIP missing before Associate")
		}
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("EnsureLoadBalancer: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.9" {
		t.Fatalf("status = %#v, want private VIP", status)
	}
	if prism.allocateCalls != 1 || prism.associateCalls != 1 || prism.getSubnetVPCCalls != 1 {
		t.Fatalf("calls allocate=%d associate=%d vpc=%d", prism.allocateCalls, prism.associateCalls, prism.getSubnetVPCCalls)
	}
	if len(associateOrder) != 2 || associateOrder[0] != "allocate" || associateOrder[1] != "associate" {
		t.Fatalf("call order = %#v, want allocate then associate", associateOrder)
	}
	if prism.lastAllocate.subnet != "external-subnet" || prism.lastAllocate.name != "ccm-lb-fip-uid-web" {
		t.Fatalf("allocate = %+v", prism.lastAllocate)
	}
	if prism.lastAssociate.extID != "fip-1" || prism.lastAssociate.privateIP != "10.0.0.9" || prism.lastAssociate.vpcExtID != "vpc-1" {
		t.Fatalf("associate = %+v", prism.lastAssociate)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.FloatingIPExtIDAnnotation] != "fip-1" ||
		got.Annotations[constants.FloatingIPAddressAnnotation] != "203.0.113.10" {
		t.Fatalf("FIP annotations = %#v", got.Annotations)
	}
	if got.Annotations[constants.MetalLBRequestedIPsAnnotation] != "10.0.0.9" {
		t.Fatalf("MetalLB still announces private VIP, got %q", got.Annotations[constants.MetalLBRequestedIPsAnnotation])
	}
}

func TestAutoIPAMMetalLBFIPMissingExternalSubnet(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{constants.FloatingIPAnnotation: constants.FloatingIPAnnotationTrue}
	prism := &countingFIPPrism{countingPrism: countingPrism{ip: "10.0.0.8"}}
	kube, dyn := newClients(svc)
	strategy := newFIPStrategy(testAutoConfig(), config.AutoIPAMMetalLBFIP{}, prism.Prism(), kube, dyn)

	if _, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil); err == nil {
		t.Fatal("expected missing externalSubnet error")
	}
	if prism.allocateCalls != 0 {
		t.Fatalf("allocate calls = %d, want 0", prism.allocateCalls)
	}
}

func TestAutoIPAMMetalLBFIPMissingVPC(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{constants.FloatingIPAnnotation: constants.FloatingIPAnnotationTrue}
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.8"},
		fipExtID:      "fip-1",
		fipAddress:    "203.0.113.10",
		subnetVPCErr:  errors.New("subnet has no VPC reference"),
	}
	kube, dyn := newClients(svc)
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	if _, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil); err == nil {
		t.Fatal("expected missing VPC error")
	}
	if prism.allocateCalls != 1 || prism.associateCalls != 0 {
		t.Fatalf("calls allocate=%d associate=%d", prism.allocateCalls, prism.associateCalls)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.FloatingIPExtIDAnnotation] != "fip-1" {
		t.Fatal("VPC failure cleared floating-ip-ext-id")
	}
}

func TestAutoIPAMMetalLBFIPAdoptsPersistedExtID(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{
		constants.FloatingIPAnnotation:                constants.FloatingIPAnnotationTrue,
		constants.LoadBalancerReservationIDAnnotation: "res-1",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerSubnetAnnotation:        "subnet-ext",
		constants.MetalLBRequestedIPsAnnotation:       "10.0.0.8",
		constants.FloatingIPExtIDAnnotation:           "fip-existing",
	}
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.8"},
		fipExtID:      "fip-existing",
		fipAddress:    "203.0.113.44",
		vpcExtID:      "vpc-1",
	}
	kube, dyn := newClients(svc)
	if err := createPool(t, dyn, newIPAddressPool("metallb-system", "uid-web", "10.0.0.8", "subnet-ext", "res-1")); err != nil {
		t.Fatal(err)
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("EnsureLoadBalancer: %v", err)
	}
	if prism.allocateCalls != 0 {
		t.Fatalf("allocate calls = %d, want 0 for persisted extID", prism.allocateCalls)
	}
	if prism.getFloatingIPCalls != 1 {
		t.Fatalf("GetFloatingIP calls = %d, want 1", prism.getFloatingIPCalls)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v", status)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.FloatingIPAddressAnnotation] != "203.0.113.44" {
		t.Fatalf("address annotation = %q", got.Annotations[constants.FloatingIPAddressAnnotation])
	}
}

func TestAutoIPAMMetalLBFIPDeleteDeassociatesThenDeletesThenBase(t *testing.T) {
	ctx := context.Background()
	svc := reservedService("default", "web", "uid-web")
	svc.Annotations[constants.FloatingIPExtIDAnnotation] = "fip-1"
	svc.Annotations[constants.FloatingIPAddressAnnotation] = "203.0.113.10"
	order := make([]string, 0, 3)
	prism := &countingFIPPrism{countingPrism: countingPrism{}}
	prism.onDeassociate = func() { order = append(order, "deassociate") }
	prism.onDeleteFIP = func() { order = append(order, "delete-fip") }
	prism.onUnreserve = func() { order = append(order, "unreserve") }
	kube, dyn := newClients(svc)
	if err := createPool(t, dyn, newIPAddressPool("metallb-system", "uid-web", "10.4.0.1", "stored-subnet", "res-1")); err != nil {
		t.Fatal(err)
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	if err := strategy.EnsureLoadBalancerDeleted(ctx, "cluster", mustGetService(t, kube, "default", "web")); err != nil {
		t.Fatalf("EnsureLoadBalancerDeleted: %v", err)
	}
	wantOrder := []string{"deassociate", "delete-fip", "unreserve"}
	if len(order) != len(wantOrder) {
		t.Fatalf("order = %#v, want %#v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("order = %#v, want %#v", order, wantOrder)
		}
	}
	got := mustGetService(t, kube, "default", "web")
	if hasFloatingIPAnnotations(got) || hasReservationAnnotations(got) {
		t.Fatalf("annotations not cleared: %#v", got.Annotations)
	}
	if poolExists(t, dyn, "metallb-system", "uid-web") {
		t.Fatal("pool still exists")
	}
}

func TestAutoIPAMMetalLBFIPGetLoadBalancerExistsWithFIP(t *testing.T) {
	strategy := &AutoIPAMMetalLBFIP{base: &AutoIPAMMetalLB{}}
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		constants.FloatingIPExtIDAnnotation:           "fip-1",
		constants.FloatingIPAddressAnnotation:         "203.0.113.10",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerReservationIDAnnotation: "res-1",
	}}}
	status, exists, err := strategy.GetLoadBalancer(context.Background(), "cluster", svc)
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v", status)
	}
}

func TestAutoIPAMMetalLBFIPOptInAfterPrivate(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{
		constants.LoadBalancerReservationIDAnnotation: "res-1",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerSubnetAnnotation:        "subnet-ext",
		constants.MetalLBRequestedIPsAnnotation:       "10.0.0.8",
	}
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.8"},
		fipExtID:      "fip-1",
		fipAddress:    "203.0.113.10",
		vpcExtID:      "vpc-1",
	}
	kube, dyn := newClients(svc)
	if err := createPool(t, dyn, newIPAddressPool("metallb-system", "uid-web", "10.0.0.8", "subnet-ext", "res-1")); err != nil {
		t.Fatal(err)
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("private ensure: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("private status = %#v", status)
	}
	if prism.allocateCalls != 0 {
		t.Fatalf("allocate before opt-in = %d", prism.allocateCalls)
	}

	live := mustGetService(t, kube, "default", "web")
	live.Annotations[constants.FloatingIPAnnotation] = constants.FloatingIPAnnotationTrue
	if _, err := kube.CoreV1().Services("default").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("patch floating-ip=true: %v", err)
	}

	status, err = strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("opt-in ensure: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("opt-in status = %#v", status)
	}
	if prism.allocateCalls != 1 || prism.associateCalls != 1 {
		t.Fatalf("calls allocate=%d associate=%d", prism.allocateCalls, prism.associateCalls)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.LoadBalancerIPAnnotation] != "10.0.0.8" {
		t.Fatalf("private VIP changed: %q", got.Annotations[constants.LoadBalancerIPAnnotation])
	}
}

func TestAutoIPAMMetalLBFIPOptOutRemovesAnnotation(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{
		constants.FloatingIPAnnotation:                constants.FloatingIPAnnotationTrue,
		constants.LoadBalancerReservationIDAnnotation: "res-1",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerSubnetAnnotation:        "subnet-ext",
		constants.MetalLBRequestedIPsAnnotation:       "10.0.0.8",
		constants.FloatingIPExtIDAnnotation:           "fip-1",
		constants.FloatingIPAddressAnnotation:         "203.0.113.10",
	}
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.8"},
		fipExtID:      "fip-1",
		fipAddress:    "203.0.113.10",
		vpcExtID:      "vpc-1",
	}
	kube, dyn := newClients(svc)
	if err := createPool(t, dyn, newIPAddressPool("metallb-system", "uid-web", "10.0.0.8", "subnet-ext", "res-1")); err != nil {
		t.Fatal(err)
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	live := mustGetService(t, kube, "default", "web")
	delete(live.Annotations, constants.FloatingIPAnnotation)
	if _, err := kube.CoreV1().Services("default").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("remove floating-ip annotation: %v", err)
	}

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("opt-out ensure: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v, want private VIP", status)
	}
	if prism.deassociateCalls != 1 || prism.deleteFIPCalls != 1 {
		t.Fatalf("calls deassociate=%d delete=%d", prism.deassociateCalls, prism.deleteFIPCalls)
	}
	got := mustGetService(t, kube, "default", "web")
	if hasFloatingIPAnnotations(got) {
		t.Fatalf("FIP annotations remain: %#v", got.Annotations)
	}
	if got.Annotations[constants.LoadBalancerIPAnnotation] != "10.0.0.8" {
		t.Fatalf("private VIP lost: %#v", got.Annotations)
	}
}

func TestAutoIPAMMetalLBFIPOptOutFalseAnnotation(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{
		constants.FloatingIPAnnotation:                "false",
		constants.LoadBalancerReservationIDAnnotation: "res-1",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerSubnetAnnotation:        "subnet-ext",
		constants.MetalLBRequestedIPsAnnotation:       "10.0.0.8",
		constants.FloatingIPExtIDAnnotation:           "fip-1",
		constants.FloatingIPAddressAnnotation:         "203.0.113.10",
	}
	prism := &countingFIPPrism{countingPrism: countingPrism{ip: "10.0.0.8"}}
	kube, dyn := newClients(svc)
	if err := createPool(t, dyn, newIPAddressPool("metallb-system", "uid-web", "10.0.0.8", "subnet-ext", "res-1")); err != nil {
		t.Fatal(err)
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)

	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("opt-out false ensure: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v", status)
	}
	if prism.deassociateCalls != 1 || prism.deleteFIPCalls != 1 {
		t.Fatalf("calls deassociate=%d delete=%d", prism.deassociateCalls, prism.deleteFIPCalls)
	}
	if hasFloatingIPAnnotations(mustGetService(t, kube, "default", "web")) {
		t.Fatal("FIP annotations remain after floating-ip=false")
	}
}

func TestAutoIPAMMetalLBFIPReconcileExternalDns(t *testing.T) {
	ctx := context.Background()
	svc := lbService("default", "web", "uid-web")
	svc.Annotations = map[string]string{
		constants.ExternalDnsHostnameAnnotation:       "web.example.com",
		constants.FloatingIPAnnotation:                constants.FloatingIPAnnotationTrue,
		constants.LoadBalancerReservationIDAnnotation: "res-1",
		constants.LoadBalancerIPAnnotation:            "10.0.0.8",
		constants.LoadBalancerSubnetAnnotation:        "subnet-ext",
		constants.MetalLBRequestedIPsAnnotation:       "10.0.0.8",
		constants.FloatingIPExtIDAnnotation:           "fip-1",
		constants.FloatingIPAddressAnnotation:         "203.0.113.10",
	}
	kube, dyn := newClients(svc)
	prism := &countingFIPPrism{
		countingPrism: countingPrism{ip: "10.0.0.8"},
		fipAddress:    "203.0.113.10",
	}
	strategy := newFIPStrategy(testAutoConfig(), testFIPConfig(), prism.Prism(), kube, dyn)
	status, err := strategy.EnsureLoadBalancer(ctx, "cluster", mustGetService(t, kube, "default", "web"), nil)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "10.0.0.8" {
		t.Fatalf("status = %#v", status)
	}
	got := mustGetService(t, kube, "default", "web")
	if got.Annotations[constants.ExternalDnsTargetAnnotation] != "203.0.113.10" {
		t.Fatalf("external DNS target = %q", got.Annotations[constants.ExternalDnsTargetAnnotation])
	}
}

type countingFIPPrism struct {
	countingPrism
	allocateCalls      int
	associateCalls     int
	deassociateCalls   int
	deleteFIPCalls     int
	getFloatingIPCalls int
	getSubnetVPCCalls  int
	fipExtID           string
	fipAddress         string
	vpcExtID           string
	allocateErr        error
	associateErr       error
	deassociateErr     error
	deleteFIPErr       error
	getFloatingIPErr   error
	subnetVPCErr       error
	onAllocate         func()
	onAssociate        func()
	onDeassociate      func()
	onDeleteFIP        func()
	onUnreserve        func()
	lastAllocate       allocateCall
	lastAssociate      associateCall
}

type allocateCall struct {
	subnet, name string
}

type associateCall struct {
	extID, privateIP, vpcExtID string
}

func (c *countingFIPPrism) Prism() *mock.MockPrism {
	base := c.countingPrism.Prism()
	base.AllocateFloatingIPOverride = func(_ context.Context, subnet, name string) (string, string, error) {
		c.allocateCalls++
		c.lastAllocate = allocateCall{subnet: subnet, name: name}
		if c.onAllocate != nil {
			c.onAllocate()
		}
		if c.allocateErr != nil {
			return "", "", c.allocateErr
		}
		return c.fipExtID, c.fipAddress, nil
	}
	base.AssociateFloatingIPToPrivateIPOverride = func(_ context.Context, extID, privateIP, vpcExtID string) error {
		c.associateCalls++
		c.lastAssociate = associateCall{extID: extID, privateIP: privateIP, vpcExtID: vpcExtID}
		if c.onAssociate != nil {
			c.onAssociate()
		}
		return c.associateErr
	}
	base.DeassociateFloatingIPOverride = func(_ context.Context, _ string) error {
		c.deassociateCalls++
		if c.onDeassociate != nil {
			c.onDeassociate()
		}
		return c.deassociateErr
	}
	base.DeleteFloatingIPOverride = func(_ context.Context, _ string) error {
		c.deleteFIPCalls++
		if c.onDeleteFIP != nil {
			c.onDeleteFIP()
		}
		return c.deleteFIPErr
	}
	base.GetFloatingIPOverride = func(_ context.Context, _ string) (string, error) {
		c.getFloatingIPCalls++
		if c.getFloatingIPErr != nil {
			return "", c.getFloatingIPErr
		}
		return c.fipAddress, nil
	}
	base.GetSubnetVPCOverride = func(_ context.Context, _ string) (string, error) {
		c.getSubnetVPCCalls++
		if c.subnetVPCErr != nil {
			return "", c.subnetVPCErr
		}
		return c.vpcExtID, nil
	}
	if c.onUnreserve != nil {
		prev := base.UnreserveIPOverride
		base.UnreserveIPOverride = func(ctx context.Context, subnet, requestID, clientContext string) error {
			c.onUnreserve()
			if prev != nil {
				return prev(ctx, subnet, requestID, clientContext)
			}
			return nil
		}
	}
	return base
}

func testFIPConfig() config.AutoIPAMMetalLBFIP {
	return config.AutoIPAMMetalLBFIP{ExternalSubnet: "external-subnet"}
}

func newFIPStrategy(autoCfg config.AutoIPAMMetalLB, fipCfg config.AutoIPAMMetalLBFIP, prism interfaces.Prism, kube kubernetes.Interface, dyn dynamic.Interface) *AutoIPAMMetalLBFIP {
	base := &AutoIPAMMetalLB{config: autoCfg, deps: Dependencies{Prism: prism, Kube: kube, Dynamic: dyn}}
	return &AutoIPAMMetalLBFIP{base: base, config: fipCfg}
}
