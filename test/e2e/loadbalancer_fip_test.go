//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/cluster-api/test/e2e"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resolveFIPSubnets returns private and external subnet extIDs, or registers a Skip/Fail It and ok=false.
func resolveFIPSubnets() (privateExtID, externalExtID string, ok bool) {
	subnetName := strings.TrimSpace(os.Getenv("NUTANIX_SUBNET_NAME"))
	externalName := strings.TrimSpace(os.Getenv("NUTANIX_EXTERNAL_SUBNET_NAME"))
	if subnetName == "" || externalName == "" {
		It("is skipped when private or external subnet names are not configured", func() {
			Skip("Skipping AutoIPAMMetalLBFIP e2e; set NUTANIX_SUBNET_NAME and NUTANIX_EXTERNAL_SUBNET_NAME")
		})
		return "", "", false
	}

	privateExtID, err := resolveSubnetExtID(ctx, subnetName)
	if err != nil {
		It("fails fast when the private subnet extID cannot be resolved from Prism Central", func() {
			Fail(err.Error())
		})
		return "", "", false
	}
	externalExtID, err = resolveSubnetExtID(ctx, externalName)
	if err != nil {
		It("fails fast when the external subnet extID cannot be resolved from Prism Central", func() {
			Fail(err.Error())
		})
		return "", "", false
	}
	return privateExtID, externalExtID, true
}

var _ = Describe("LoadBalancer AutoIPAMMetalLBFIP lifecycle (default project)", Label("autoipam-fip"), func() {
	privateExtID, externalExtID, ok := resolveFIPSubnets()
	if !ok {
		return
	}

	e2e.QuickStartSpec(ctx, func() e2e.QuickStartSpecInput {
		return e2e.QuickStartSpecInput{
			E2EConfig:             e2eConfig,
			Flavor:                stringPtr("default-project"),
			ClusterctlConfigPath:  clusterctlConfigPath,
			BootstrapClusterProxy: bootstrapClusterProxy,
			ArtifactFolder:        artifactFolder,
			SkipCleanup:           skipCleanup,
			ClusterctlVariables: map[string]string{
				"NUTANIX_PC_PROJECT":             "",
				"NUTANIX_LOADBALANCER_STRATEGY":  "AutoIPAMMetalLBFIP",
				"NUTANIX_SUBNET_EXTID":           privateExtID,
				"NUTANIX_EXTERNAL_SUBNET_EXTID": externalExtID,
			},
			PostMachinesProvisioned: func(proxy framework.ClusterProxy, namespace, clusterName string) {
				workload := proxy.GetWorkloadCluster(ctx, namespace, clusterName)
				installMetalLB(workload)
				applyYAML(workload, l2AutoIPAMYAML, "apply AutoIPAM L2Advertisement")
				runAutoIPAMMetalLBFIPLifecycle(workload, privateExtID)
			},
		}
	})
})

var _ = Describe("LoadBalancer AutoIPAMMetalLBFIP lifecycle (non-default project)", Label("autoipam-fip-non-default"), func() {
	privateExtID, externalExtID, ok := resolveFIPSubnets()
	if !ok {
		return
	}

	expectedPCProject := strings.TrimSpace(os.Getenv(pcProjectEnv))
	if expectedPCProject == "" {
		It("is skipped when project-routing env is not configured", func() {
			Skip(fmt.Sprintf("Skipping AutoIPAMMetalLBFIP non-default-project e2e; set %s", pcProjectEnv))
		})
		return
	}
	if _, _, err := resolveProjectAndResourceGroupUUIDs(ctx, expectedPCProject); err != nil {
		It("fails fast when the project/resource-group UUIDs cannot be resolved from Prism Central", func() {
			Fail(err.Error())
		})
		return
	}

	e2e.QuickStartSpec(ctx, func() e2e.QuickStartSpecInput {
		clusterctlVariables := map[string]string{
			"NUTANIX_PC_PROJECT":             expectedPCProject,
			"NUTANIX_LOADBALANCER_STRATEGY":  "AutoIPAMMetalLBFIP",
			"NUTANIX_SUBNET_EXTID":           privateExtID,
			"NUTANIX_EXTERNAL_SUBNET_EXTID": externalExtID,
		}
		const nonProjectScopedImageNameEnv = "NUTANIX_NON_PROJECT_SCOPED_MACHINE_TEMPLATE_IMAGE_NAME"
		if imageName := strings.TrimSpace(e2eConfig.GetVariableOrEmpty(nonProjectScopedImageNameEnv)); imageName != "" {
			clusterctlVariables["NUTANIX_MACHINE_TEMPLATE_IMAGE_NAME"] = imageName
		}

		return e2e.QuickStartSpecInput{
			E2EConfig:             e2eConfig,
			Flavor:                stringPtr("non-default-project"),
			ClusterctlConfigPath:  clusterctlConfigPath,
			BootstrapClusterProxy: bootstrapClusterProxy,
			ArtifactFolder:        artifactFolder,
			SkipCleanup:           skipCleanup,
			ClusterctlVariables:   clusterctlVariables,
			PostMachinesProvisioned: func(proxy framework.ClusterProxy, namespace, clusterName string) {
				workload := proxy.GetWorkloadCluster(ctx, namespace, clusterName)
				installMetalLB(workload)
				applyYAML(workload, l2AutoIPAMYAML, "apply AutoIPAM L2Advertisement")
				runAutoIPAMMetalLBFIPLifecycle(workload, privateExtID)
			},
		}
	})
})

var _ = Describe("LoadBalancer AutoIPAMMetalLBFIP lifecycle (project-scoped user)", Label("autoipam-fip-project-scoped"), func() {
	privateExtID, externalExtID, ok := resolveFIPSubnets()
	if !ok {
		return
	}

	const (
		projectScopedUserEnv     = "NUTANIX_PROJECT_SCOPED_USER"
		projectScopedPasswordEnv = "NUTANIX_PROJECT_SCOPED_PASSWORD"
	)
	projectScopedUser := strings.TrimSpace(os.Getenv(projectScopedUserEnv))
	projectScopedPassword := strings.TrimSpace(os.Getenv(projectScopedPasswordEnv))
	pcProject := strings.TrimSpace(os.Getenv(pcProjectEnv))
	if projectScopedUser == "" || projectScopedPassword == "" || pcProject == "" {
		It("is skipped when project-scoped env is not configured", func() {
			Skip(fmt.Sprintf(
				"Skipping AutoIPAMMetalLBFIP project-scoped e2e; set %s, %s and %s",
				projectScopedUserEnv, projectScopedPasswordEnv, pcProjectEnv,
			))
		})
		return
	}
	if _, _, err := resolveProjectAndResourceGroupUUIDs(ctx, pcProject); err != nil {
		It("fails fast when the project/resource-group UUIDs cannot be resolved from Prism Central", func() {
			Fail(err.Error())
		})
		return
	}

	e2e.QuickStartSpec(ctx, func() e2e.QuickStartSpecInput {
		clusterctlVariables := map[string]string{
			"NUTANIX_PROJECT_SCOPED_USER":     projectScopedUser,
			"NUTANIX_PROJECT_SCOPED_PASSWORD": projectScopedPassword,
			"NUTANIX_PC_PROJECT":              pcProject,
			"NUTANIX_LOADBALANCER_STRATEGY":   "AutoIPAMMetalLBFIP",
			"NUTANIX_SUBNET_EXTID":            privateExtID,
			"NUTANIX_EXTERNAL_SUBNET_EXTID":  externalExtID,
		}
		const projectScopedImageNameEnv = "NUTANIX_PROJECT_SCOPED_MACHINE_TEMPLATE_IMAGE_NAME"
		if imageName := strings.TrimSpace(e2eConfig.GetVariableOrEmpty(projectScopedImageNameEnv)); imageName != "" {
			clusterctlVariables["NUTANIX_MACHINE_TEMPLATE_IMAGE_NAME"] = imageName
		}

		return e2e.QuickStartSpecInput{
			E2EConfig:             e2eConfig,
			Flavor:                stringPtr("project-scoped-user"),
			ClusterctlConfigPath:  clusterctlConfigPath,
			BootstrapClusterProxy: bootstrapClusterProxy,
			ArtifactFolder:        artifactFolder,
			SkipCleanup:           skipCleanup,
			ClusterctlVariables:   clusterctlVariables,
			PostMachinesProvisioned: func(proxy framework.ClusterProxy, namespace, clusterName string) {
				workload := proxy.GetWorkloadCluster(ctx, namespace, clusterName)
				installMetalLB(workload)
				applyYAML(workload, l2AutoIPAMYAML, "apply AutoIPAM L2Advertisement")
				runAutoIPAMMetalLBFIPLifecycle(workload, privateExtID)
			},
		}
	})
})

func runAutoIPAMMetalLBFIPLifecycle(workload framework.ClusterProxy, privateSubnetExtID string) {
	privateVIPForConn := func(service *corev1.Service, _ string) string {
		privateIP := serviceAnnotation(service, loadBalancerIPAnnotation)
		Expect(privateIP).NotTo(BeEmpty(), "private VIP annotation required for connectivity")
		return privateIP
	}

	By("Create-time FIP-opted-in Service")
	fipSvc := runLoadBalancerLifecycle(workload, loadBalancerLifecycleOptions{
		ServiceName:    "agnhost-fip",
		DeploymentName: "agnhost",
		Annotations:    map[string]string{floatingIPAnnotation: floatingIPAnnotationTrue},
		ConnectivityIP: privateVIPForConn,
	}, func(service *corev1.Service, ingressIP string) {
		assertFIPService(workload, service, ingressIP, privateSubnetExtID)
		assertExternalFloatingIPConnectivity(ingressIP)
	})
	fipUID := string(fipSvc.UID)
	fipExtID := serviceAnnotation(fipSvc, floatingIPExtIDAnnotation)
	DeferCleanup(func() {
		_ = unreserveIPsByContext(ctx, privateSubnetExtID, uuid.NewString(), fipUID)
		_ = deleteFloatingIP(ctx, fipExtID)
	})

	By("Create-time private-only Service under AutoIPAMMetalLBFIP")
	privSvc := runLoadBalancerLifecycle(workload, loadBalancerLifecycleOptions{
		ServiceName:      "agnhost-private",
		SkipDeployment:   true,
		SkipConnectivity: false,
		ConnectivityIP:   privateVIPForConn,
	}, func(service *corev1.Service, ingressIP string) {
		assertPrivateOnlyUnderFIPStrategy(workload, service, ingressIP, privateSubnetExtID)
	})
	privUID := string(privSvc.UID)
	DeferCleanup(func() {
		_ = unreserveIPsByContext(ctx, privateSubnetExtID, uuid.NewString(), privUID)
	})

	By("Opt-in after private: patch floating-ip=true")
	privateVIPBefore := serviceAnnotation(privSvc, loadBalancerIPAnnotation)
	patchFloatingIPAnnotation(workload, privSvc, floatingIPAnnotationTrue)
	waitForFloatingIPAllocated(workload, client.ObjectKeyFromObject(privSvc))
	Expect(workload.GetClient().Get(ctx, client.ObjectKeyFromObject(privSvc), privSvc)).To(Succeed())
	assertFIPService(workload, privSvc, privSvc.Status.LoadBalancer.Ingress[0].IP, privateSubnetExtID)
	Expect(serviceAnnotation(privSvc, loadBalancerIPAnnotation)).To(Equal(privateVIPBefore))
	assertExternalFloatingIPConnectivity(serviceAnnotation(privSvc, floatingIPAddressAnnotation))
	assertConnectivity(workload, "agnhost-private-optin", privateVIPBefore)
	privFIPExtID := serviceAnnotation(privSvc, floatingIPExtIDAnnotation)
	DeferCleanup(func() {
		_ = deleteFloatingIP(ctx, privFIPExtID)
	})

	By("Opt-out after FIP: remove floating-ip annotation")
	fipBeforeOptOut := serviceAnnotation(fipSvc, floatingIPExtIDAnnotation)
	privateVIPFIPSvc := serviceAnnotation(fipSvc, loadBalancerIPAnnotation)
	patchFloatingIPAnnotation(workload, fipSvc, "")
	waitForFloatingIPReleased(workload, client.ObjectKeyFromObject(fipSvc), fipBeforeOptOut)
	Expect(workload.GetClient().Get(ctx, client.ObjectKeyFromObject(fipSvc), fipSvc)).To(Succeed())
	assertPrivateOnlyUnderFIPStrategy(workload, fipSvc, fipSvc.Status.LoadBalancer.Ingress[0].IP, privateSubnetExtID)
	Expect(serviceAnnotation(fipSvc, loadBalancerIPAnnotation)).To(Equal(privateVIPFIPSvc))
	assertConnectivity(workload, "agnhost-fip-optout", privateVIPFIPSvc)

	By("Opt-out after FIP: set floating-ip=false")
	patchFloatingIPAnnotation(workload, privSvc, floatingIPAnnotationTrue)
	waitForFloatingIPAllocated(workload, client.ObjectKeyFromObject(privSvc))
	Expect(workload.GetClient().Get(ctx, client.ObjectKeyFromObject(privSvc), privSvc)).To(Succeed())
	falseExtID := serviceAnnotation(privSvc, floatingIPExtIDAnnotation)
	patchFloatingIPAnnotation(workload, privSvc, "false")
	waitForFloatingIPReleased(workload, client.ObjectKeyFromObject(privSvc), falseExtID)
	Expect(workload.GetClient().Get(ctx, client.ObjectKeyFromObject(privSvc), privSvc)).To(Succeed())
	assertPrivateOnlyUnderFIPStrategy(workload, privSvc, privSvc.Status.LoadBalancer.Ingress[0].IP, privateSubnetExtID)

	By("Deleting FIP lifecycle Services and waiting for release")
	for _, svc := range []*corev1.Service{fipSvc, privSvc} {
		uid := string(svc.UID)
		Expect(workload.GetClient().Delete(ctx, svc)).To(Succeed())
		waitForLoadBalancerServiceDeleted(workload, client.ObjectKeyFromObject(svc))
		Eventually(func() bool {
			_, err := workloadDynamic(workload).Resource(ipAddressPoolGVR).Namespace(metalLBNamespace).Get(ctx, uid, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, lbCleanupTimeout, 5*time.Second).Should(BeTrue(), "IPAddressPool for %s should be deleted", uid)
		Eventually(func() []string {
			ips, err := reservedIPsByContext(ctx, privateSubnetExtID, uid)
			Expect(err).NotTo(HaveOccurred())
			return ips
		}, lbCleanupTimeout, 5*time.Second).Should(BeEmpty(), "Prism reservation for %s should be gone", uid)
	}
	for _, extID := range []string{fipExtID, privFIPExtID, falseExtID, fipBeforeOptOut} {
		if extID == "" {
			continue
		}
		Eventually(func() bool {
			exists, err := floatingIPExists(ctx, extID)
			Expect(err).NotTo(HaveOccurred())
			return !exists
		}, lbCleanupTimeout, 5*time.Second).Should(BeTrue(), "Floating IP %s should be gone", extID)
	}
}

func assertFIPService(workload framework.ClusterProxy, service *corev1.Service, ingressIP, privateSubnetExtID string) {
	privateIP := serviceAnnotation(service, loadBalancerIPAnnotation)
	Expect(privateIP).NotTo(BeEmpty())
	Expect(ingressIP).NotTo(Equal(privateIP), "status ingress should be the Floating IP, not the private VIP")
	Expect(serviceAnnotation(service, floatingIPAddressAnnotation)).To(Equal(ingressIP))
	Expect(serviceAnnotation(service, floatingIPExtIDAnnotation)).NotTo(BeEmpty())
	Expect(serviceAnnotation(service, loadBalancerReservationIDAnnotation)).NotTo(BeEmpty())
	Expect(serviceAnnotation(service, loadBalancerSubnetAnnotation)).To(Equal(privateSubnetExtID))
	Expect(serviceAnnotation(service, metalLBRequestedIPsAnnotation)).To(Equal(privateIP))

	pool, err := workloadDynamic(workload).Resource(ipAddressPoolGVR).Namespace(metalLBNamespace).Get(ctx, string(service.UID), metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	addresses, found, err := unstructured.NestedStringSlice(pool.Object, "spec", "addresses")
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue())
	Expect(addresses).To(Equal([]string{privateIP + "/32"}))
	Expect(pool.GetLabels()[loadBalancerPoolTypeLabel]).To(Equal(loadBalancerPoolTypeAutoIPAM))

	extID := serviceAnnotation(service, floatingIPExtIDAnnotation)
	address, err := getFloatingIP(ctx, extID)
	Expect(err).NotTo(HaveOccurred())
	Expect(address).To(Equal(ingressIP))
}

func assertPrivateOnlyUnderFIPStrategy(workload framework.ClusterProxy, service *corev1.Service, ingressIP, privateSubnetExtID string) {
	assertAutoIPAMService(workload, service, ingressIP, privateSubnetExtID)
	Expect(serviceAnnotation(service, floatingIPExtIDAnnotation)).To(BeEmpty())
	Expect(serviceAnnotation(service, floatingIPAddressAnnotation)).To(BeEmpty())
}

func patchFloatingIPAnnotation(workload framework.ClusterProxy, service *corev1.Service, value string) {
	Eventually(func(g Gomega) {
		current := &corev1.Service{}
		g.Expect(workload.GetClient().Get(ctx, client.ObjectKeyFromObject(service), current)).To(Succeed())
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		if value == "" {
			delete(current.Annotations, floatingIPAnnotation)
		} else {
			current.Annotations[floatingIPAnnotation] = value
		}
		g.Expect(workload.GetClient().Update(ctx, current)).To(Succeed())
		*service = *current
	}, 2*time.Minute, 2*time.Second).Should(Succeed())
}

func waitForFloatingIPAllocated(workload framework.ClusterProxy, key client.ObjectKey) {
	Eventually(func(g Gomega) {
		current := &corev1.Service{}
		g.Expect(workload.GetClient().Get(ctx, key, current)).To(Succeed())
		g.Expect(serviceAnnotation(current, floatingIPExtIDAnnotation)).NotTo(BeEmpty())
		g.Expect(serviceAnnotation(current, floatingIPAddressAnnotation)).NotTo(BeEmpty())
		g.Expect(current.Status.LoadBalancer.Ingress).NotTo(BeEmpty())
		g.Expect(current.Status.LoadBalancer.Ingress[0].IP).To(Equal(serviceAnnotation(current, floatingIPAddressAnnotation)))
	}, 10*time.Minute, 5*time.Second).Should(Succeed())
}

func waitForFloatingIPReleased(workload framework.ClusterProxy, key client.ObjectKey, previousExtID string) {
	Eventually(func(g Gomega) {
		current := &corev1.Service{}
		g.Expect(workload.GetClient().Get(ctx, key, current)).To(Succeed())
		g.Expect(serviceAnnotation(current, floatingIPExtIDAnnotation)).To(BeEmpty())
		g.Expect(serviceAnnotation(current, floatingIPAddressAnnotation)).To(BeEmpty())
		privateIP := serviceAnnotation(current, loadBalancerIPAnnotation)
		g.Expect(privateIP).NotTo(BeEmpty())
		g.Expect(current.Status.LoadBalancer.Ingress).NotTo(BeEmpty())
		g.Expect(current.Status.LoadBalancer.Ingress[0].IP).To(Equal(privateIP))
		if previousExtID != "" {
			exists, err := floatingIPExists(ctx, previousExtID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(exists).To(BeFalse())
		}
	}, 10*time.Minute, 5*time.Second).Should(Succeed())
}

func assertExternalFloatingIPConnectivity(fip string) {
	Byf("Checking external connectivity from runner to http://%s", fip)
	client := &http.Client{Timeout: 5 * time.Second}
	Eventually(func(g Gomega) {
		resp, err := client.Get(fmt.Sprintf("http://%s/", fip))
		g.Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()
		g.Expect(resp.StatusCode).To(BeNumerically("<", 500))
		_, _ = io.Copy(io.Discard, resp.Body)
	}, 5*time.Minute, 5*time.Second).Should(Succeed())
}
