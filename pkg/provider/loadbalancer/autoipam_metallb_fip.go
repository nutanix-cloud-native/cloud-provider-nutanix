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
	"fmt"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	cloudprovider "k8s.io/cloud-provider"

	"github.com/nutanix-cloud-native/cloud-provider-nutanix/internal/constants"
	"github.com/nutanix-cloud-native/cloud-provider-nutanix/pkg/provider/config"
)

// AutoIPAMMetalLBFIP wraps AutoIPAMMetalLB and optionally allocates a Prism
// Floating IP associated to the private VIP. Selecting this strategy alone is
// not enough: a Service must also set ccm.nutanix.com/floating-ip=true.
type AutoIPAMMetalLBFIP struct {
	base   *AutoIPAMMetalLB
	config config.AutoIPAMMetalLBFIP
}

var _ Strategy = (*AutoIPAMMetalLBFIP)(nil)

// Name returns the strategy name.
func (*AutoIPAMMetalLBFIP) Name() string { return StrategyAutoIPAMMetalLBFIP }

// GetLoadBalancer returns base strategy status.
func (s *AutoIPAMMetalLBFIP) GetLoadBalancer(ctx context.Context, clusterName string, service *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	return s.base.GetLoadBalancer(ctx, clusterName, service)
}

// EnsureLoadBalancer reserves the private VIP via AutoIPAMMetalLB, then
// optionally allocates and associates a Floating IP when the Service opts in.
func (s *AutoIPAMMetalLBFIP) EnsureLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	if service == nil || service.Spec.Type != v1.ServiceTypeLoadBalancer {
		return nil, fmt.Errorf("AutoIPAMMetalLBFIP activate requires a LoadBalancer Service")
	}
	status, err := s.base.EnsureLoadBalancer(ctx, clusterName, service, nodes)
	if err != nil {
		return nil, err
	}
	if !floatingIPOptedIn(service) {
		if err := s.releaseFloatingIPIfPresent(ctx, service); err != nil {
			return nil, retryAfterError(err)
		}
		return status, nil
	}

	_, err = s.ensureFloatingIP(ctx, service)
	if err != nil {
		return nil, retryAfterError(err)
	}

	if err := s.reconcileExternalDns(ctx, service); err != nil {
		return nil, retryAfterError(err)
	}

	return status, nil
}

// UpdateLoadBalancer returns ImplementedElsewhere. MetalLB owns host membership
// and advertisement of the private VIP.
func (*AutoIPAMMetalLBFIP) UpdateLoadBalancer(context.Context, string, *v1.Service, []*v1.Node) error {
	return cloudprovider.ImplementedElsewhere
}

// EnsureLoadBalancerDeleted deassociates and deletes any Floating IP, then
// delegates private unreserve and pool delete to AutoIPAMMetalLB.
func (s *AutoIPAMMetalLBFIP) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, service *v1.Service) error {
	if service == nil {
		return nil
	}
	if err := s.deleteFloatingIP(ctx, service); err != nil {
		return retryAfterError(err)
	}
	return s.base.EnsureLoadBalancerDeleted(ctx, clusterName, service)
}

func (s *AutoIPAMMetalLBFIP) ensureFloatingIP(ctx context.Context, service *v1.Service) (string, error) {
	if s.config.ExternalSubnet == "" {
		return "", fmt.Errorf("loadBalancer.autoIPAMMetalLBFIP.externalSubnet is empty; set the Prism external subnet extID before using strategy %s with %s=%s",
			StrategyAutoIPAMMetalLBFIP, constants.FloatingIPAnnotation, constants.FloatingIPAnnotationTrue)
	}
	if s.base.config.Subnet == "" {
		return "", fmt.Errorf("loadBalancer.autoIPAMMetalLB.subnet is empty; required to resolve VPC for Floating IP association")
	}

	live, err := s.base.liveService(ctx, service)
	if err != nil {
		return "", err
	}
	uid, err := serviceUID(live, service)
	if err != nil {
		return "", err
	}
	privateIP := serviceAnnotation(live, constants.LoadBalancerIPAnnotation)
	if privateIP == "" {
		return "", fmt.Errorf("service %s has no private load-balancer IP to associate a Floating IP with", uid)
	}

	prism, err := s.base.prism()
	if err != nil {
		return "", err
	}

	extID := serviceAnnotation(live, constants.FloatingIPExtIDAnnotation)
	address := serviceAnnotation(live, constants.FloatingIPAddressAnnotation)
	if extID == "" {
		allocatedExtID, allocatedAddress, allocErr := prism.AllocateFloatingIP(ctx, s.config.ExternalSubnet, floatingIPName(uid))
		if allocErr != nil {
			return "", allocErr
		}
		extID = allocatedExtID
		address = allocatedAddress
		live, err = s.base.updateService(ctx, live.Namespace, live.Name, func(svc *v1.Service) {
			setServiceAnnotation(svc, constants.FloatingIPExtIDAnnotation, extID)
			setServiceAnnotation(svc, constants.FloatingIPAddressAnnotation, address)
		})
		if err != nil {
			return "", fmt.Errorf("persist floating IP: %w", err)
		}
	} else if address == "" {
		address, err = prism.GetFloatingIP(ctx, extID)
		if err != nil {
			return "", err
		}
		live, err = s.base.updateService(ctx, live.Namespace, live.Name, func(svc *v1.Service) {
			setServiceAnnotation(svc, constants.FloatingIPAddressAnnotation, address)
		})
		if err != nil {
			return "", fmt.Errorf("persist floating IP address: %w", err)
		}
	}

	vpcExtID, err := prism.GetSubnetVPC(ctx, s.base.config.Subnet)
	if err != nil {
		return "", err
	}
	if err := prism.AssociateFloatingIPToPrivateIP(ctx, extID, privateIP, vpcExtID); err != nil {
		return "", err
	}

	if serviceAnnotation(live, constants.FloatingIPAddressAnnotation) != address {
		if _, err := s.base.updateService(ctx, live.Namespace, live.Name, func(svc *v1.Service) {
			setServiceAnnotation(svc, constants.FloatingIPExtIDAnnotation, extID)
			setServiceAnnotation(svc, constants.FloatingIPAddressAnnotation, address)
		}); err != nil {
			return "", fmt.Errorf("persist floating IP annotations: %w", err)
		}
	}
	return address, nil
}

func (s *AutoIPAMMetalLBFIP) reconcileExternalDns(ctx context.Context, service *v1.Service) error {
	if !externalDnsOptedIn(service) {
		if hasExternalDnsTargetAnnotations(service) {
			if _, err := s.base.updateService(ctx, service.Namespace, service.Name, func(svc *v1.Service) {
				delete(svc.Annotations, constants.ExternalDnsTargetAnnotation)
			}); err != nil {
				return fmt.Errorf("clear external DNS target: %w", err)
			}
		}
		return nil
	}

	if fipAddress := serviceAnnotation(service, constants.FloatingIPAddressAnnotation); fipAddress != "" {
		if _, err := s.base.updateService(ctx, service.Namespace, service.Name, func(svc *v1.Service) {
			setServiceAnnotation(svc, constants.ExternalDnsTargetAnnotation, fipAddress)
		}); err != nil {
			return fmt.Errorf("persist external DNS target: %w", err)
		}
	}

	return nil
}

func (s *AutoIPAMMetalLBFIP) releaseFloatingIPIfPresent(ctx context.Context, service *v1.Service) error {
	live, err := s.base.liveService(ctx, service)
	if err != nil {
		return err
	}
	if !hasFloatingIPAnnotations(live) {
		return nil
	}
	return s.deleteFloatingIP(ctx, live)
}

func (s *AutoIPAMMetalLBFIP) deleteFloatingIP(ctx context.Context, service *v1.Service) error {
	live, gone, err := s.base.serviceForDelete(ctx, service)
	if err != nil {
		return err
	}
	if live == nil {
		return nil
	}

	extID := serviceAnnotation(live, constants.FloatingIPExtIDAnnotation)
	if extID == "" {
		if gone || !hasFloatingIPAnnotations(live) {
			return nil
		}
		if _, err := s.base.updateService(ctx, live.Namespace, live.Name, clearFloatingIPAnnotations); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		return nil
	}

	prism, err := s.base.prism()
	if err != nil {
		return err
	}
	if err := prism.DeassociateFloatingIP(ctx, extID); err != nil {
		return fmt.Errorf("deassociate floating IP %s: %w", extID, err)
	}
	if err := prism.DeleteFloatingIP(ctx, extID); err != nil {
		return fmt.Errorf("delete floating IP %s: %w", extID, err)
	}

	if gone {
		return nil
	}
	if !hasFloatingIPAnnotations(live) {
		return nil
	}
	if _, err := s.base.updateService(ctx, live.Namespace, live.Name, clearFloatingIPAnnotations); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

func floatingIPOptedIn(service *v1.Service) bool {
	return serviceAnnotation(service, constants.FloatingIPAnnotation) == constants.FloatingIPAnnotationTrue
}

func externalDnsOptedIn(service *v1.Service) bool {
	return hasExternalDnsHostnameAnnotations(service)
}

func floatingIPName(serviceUID string) string {
	return "ccm-lb-fip-" + serviceUID
}

func hasExternalDnsHostnameAnnotations(service *v1.Service) bool {
	return serviceAnnotation(service, constants.ExternalDnsHostnameAnnotation) != ""
}

func hasExternalDnsTargetAnnotations(service *v1.Service) bool {
	return serviceAnnotation(service, constants.ExternalDnsTargetAnnotation) != ""
}

func hasFloatingIPAnnotations(service *v1.Service) bool {
	return serviceAnnotation(service, constants.FloatingIPExtIDAnnotation) != "" ||
		serviceAnnotation(service, constants.FloatingIPAddressAnnotation) != ""
}

func clearFloatingIPAnnotations(service *v1.Service) {
	if service == nil || service.Annotations == nil {
		return
	}
	delete(service.Annotations, constants.FloatingIPExtIDAnnotation)
	delete(service.Annotations, constants.FloatingIPAddressAnnotation)
}
