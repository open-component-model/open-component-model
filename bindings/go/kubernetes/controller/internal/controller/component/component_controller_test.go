package component

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"

	"ocm.software/open-component-model/bindings/go/descriptor/normalisation"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha3"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	signingv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
)

const (
	ComponentObj = "test-component"
	Version1     = "1.0.0"
	Version2     = "1.0.1"
)

var _ = Describe("Component Controller", func() {
	var ctfpath string

	BeforeEach(func() {
		ctfpath = GinkgoT().TempDir()
	})

	Context("component controller", func() {
		var repositoryObj *v1alpha1.Repository
		var namespace *corev1.Namespace
		var componentName, repositoryName string

		BeforeEach(func(ctx SpecContext) {
			repositoryName = "ocm-repository-" + test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)
			componentName = "ocm.software/test-component-" + test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)

			namespaceName := test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)
			namespace = &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: namespaceName,
				},
			}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		})

		AfterEach(func(ctx SpecContext) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(repositoryObj), repositoryObj)
			if !errors.IsNotFound(err) {

				By("deleting the repository")
				Expect(k8sClient.Delete(ctx, repositoryObj)).To(Succeed())
				Eventually(func(ctx context.Context) error {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(repositoryObj), repositoryObj)
					if errors.IsNotFound(err) {
						return nil
					}

					if err != nil {
						return err
					}

					return fmt.Errorf("expect not-found error for ocm repository %s, but got no error", repositoryObj.GetName())
				}, "15s").WithContext(ctx).Should(Succeed())
			}

			components := &v1alpha1.ComponentList{}

			Expect(k8sClient.List(ctx, components, client.InNamespace(namespace.GetName()))).To(Succeed())
			Expect(components.Items).To(BeEmpty())
		})

		It("reconciles a component", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version":                       Version1,
				"Status.Component.Digest.NormalisationAlgorithm": v4alpha3.Algorithm,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("does not reconcile when the repository is not ready", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("marking the repository as not ready")
			apimeta.SetStatusCondition(&repositoryObj.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  "notReady",
				Message: "reason",
			})
			Expect(k8sClient.Status().Update(ctx, repositoryObj)).To(Succeed())

			By("creating a component object")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetResourceFailedReason)

			By("deleting the resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("does reconcile when an unready ocm repository gets ready", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("marking the repository as not ready")
			apimeta.SetStatusCondition(&repositoryObj.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  "notReady",
				Message: "reason",
			})
			Expect(k8sClient.Status().Update(ctx, repositoryObj)).To(Succeed())

			By("creating a component object")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetResourceFailedReason)

			By("marking the repository as ready")
			apimeta.SetStatusCondition(&repositoryObj.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.SucceededReason,
				Message: "ready",
			})
			Expect(k8sClient.Status().Update(ctx, repositoryObj)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("deleting the resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("grabs the new version when it becomes available", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: ">=1.0.0"},
					Interval:  metav1.Duration{Duration: time.Second},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("increasing the component version")
			desc2 := &descruntime.Descriptor{
				Component: descruntime.Component{
					ComponentMeta: descruntime.ComponentMeta{
						ObjectMeta: descruntime.ObjectMeta{
							Name:    componentName,
							Version: Version2,
						},
					},
					Provider: descruntime.Provider{Name: "ocm.software"},
				},
			}
			Expect(repo.AddComponentVersion(ctx, desc2)).To(Succeed())

			By("checking that the increased version has been discovered successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version2,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("does not grab lower version if downgrade is denied", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "0.0.3",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "0.0.2",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component:       componentName,
					DowngradePolicy: v1alpha1.DowngradePolicyDeny,
					Version:         &v1alpha1.VersionSelector{Constraint: "0.0.3"},
					Interval:        metav1.Duration{Duration: time.Second},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "0.0.3",
			})

			By("trying to decrease component version")
			component.Spec.Version = &v1alpha1.VersionSelector{Constraint: "0.0.2"}
			Expect(k8sClient.Update(ctx, component)).To(Succeed())

			By("checking that downgrade was not allowed")
			Eventually(func(ctx context.Context) error {
				err := k8sClient.Get(ctx, types.NamespacedName{Name: component.Name, Namespace: component.Namespace}, component)
				if err != nil {
					return err
				}

				cond := apimeta.FindStatusCondition(component.GetConditions(), v1alpha1.ReadyCondition)
				expectedMessage := "component version cannot be downgraded from version 0.0.3 to version 0.0.2"
				if cond.Message != expectedMessage {
					return fmt.Errorf("expected ready-condition message to be '%s', but got '%s'", expectedMessage, cond.Message)
				}

				return nil
			}, "15s").WithContext(ctx).Should(Succeed())
			Expect(component.Status.Component.Version).To(Equal("0.0.3"))

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("grabs lower version if downgrade is allowed", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "0.0.3",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "0.0.2",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component:       componentName,
					DowngradePolicy: v1alpha1.DowngradePolicyAllow,
					Version:         &v1alpha1.VersionSelector{Constraint: "<1.0.0"},
					Interval:        metav1.Duration{Duration: time.Second},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "0.0.3",
			})

			By("decreasing the component version")
			component.Spec.Version = &v1alpha1.VersionSelector{Constraint: "0.0.2"}
			Expect(k8sClient.Update(ctx, component)).To(Succeed())

			By("checking that the decreased version has been discovered successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "0.0.2",
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("normalizes a component version with a plus", func(ctx SpecContext) {
			componentObjName := ComponentObj + "-with-plus"
			componentVersionPlus := Version1 + "+componentversionsuffix"

			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: componentVersionPlus,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component resource")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      componentObjName,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: componentVersionPlus},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": componentVersionPlus,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("blocks deletion of a component when a resource is referencing it", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.0.0",
			})

			By("creating a resource that references the component")
			resource := test.MockResource(ctx, "test-resource", component.GetNamespace(), &test.MockResourceOptions{
				ComponentRef: corev1.LocalObjectReference{
					Name: component.GetName(),
				},
				Clnt:     k8sClient,
				Recorder: recorder,
			})

			By("Deleting the component and checking for ready condition")
			Expect(k8sClient.Delete(ctx, component)).To(Succeed())
			Eventually(func(ctx context.Context) error {
				comp := &v1alpha1.Component{}
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(component), comp)
				if err != nil {
					return err
				}

				readyCond := apimeta.FindStatusCondition(comp.GetConditions(), v1alpha1.ReadyCondition)
				var reason string
				if readyCond != nil {
					reason = readyCond.Reason
				}
				if reason != v1alpha1.DeletionFailedReason {
					return fmt.Errorf(
						"expected component ready-condition reason to be %s, but it was %s",
						v1alpha1.DeletionFailedReason,
						reason,
					)
				}

				return nil
			}, "15s").WithContext(ctx).Should(Succeed())

			By("delete resources manually")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			test.DeleteObject(ctx, k8sClient, resource)
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("returns an error when specified semver is not found", func(ctx SpecContext) {
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version2,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetComponentVersionFailedReason)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("respects SemverFilter to exclude non-matching versions", func(ctx SpecContext) {
			// SemverFilter is a regex applied to the version list before the
			// Semver constraint picks a winner. Here the filter accepts only
			// canonical MAJOR.MINOR.PATCH (no pre-release suffix), so the
			// "1.1.0-rc.1" build must be excluded and the constraint
			// ">=1.0.0-0" should resolve to the highest remaining release,
			// "1.2.0".
			By("creating component versions, mixing release and pre-release builds")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "1.0.0",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "1.1.0-rc.1",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: "1.2.0",
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component constrained by a constraint and a release-only filter")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component:    componentName,
					Semver:       ">=1.0.0-0",                //nolint:staticcheck // backwards-compatibility test for deprecated field
					SemverFilter: `^[0-9]+\.[0-9]+\.[0-9]+$`, //nolint:staticcheck // backwards-compatibility test for deprecated field
					Interval:     metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the highest non-pre-release version was selected")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.2.0",
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("fails reconciliation when SemverFilter is an invalid regex", func(ctx SpecContext) {
			// An unparseable regex must surface as a CheckVersion failure
			// rather than crashing the reconciler or silently disabling the
			// filter.
			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating a component with an invalid SemverFilter regex")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version: &v1alpha1.VersionSelector{
						Constraint: ">=1.0.0",
						Filter:     "(",
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.CheckVersionFailedReason)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("verifies the signing of a component version", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component version")
			signatureName := "test-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signature, pubKey := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

			desc.Signatures = append(desc.Signatures, signature)
			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config holding the verification configuration")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureName,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: pubKey,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("fails to verify the signing of a component version with a mismatching public key", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component version")
			signatureName := "test-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signature, _ := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

			desc.Signatures = append(desc.Signatures, signature)
			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("signing a second time to obtain an unrelated public key")
			_, foreignPubKey := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config holding the wrong public key")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureName,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: foreignPubKey,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetComponentVersionFailedReason)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		DescribeTable("verifies configured signatures on a component version that is not safely digestible",
			func(ctx SpecContext, sign bool, useWrongKey bool, failure string) {
				signatureName := "test-signature"
				desc := &descruntime.Descriptor{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
						References: []descruntime.Reference{{
							ElementMeta: descruntime.ElementMeta{ObjectMeta: descruntime.ObjectMeta{Name: "child", Version: Version1}},
							Component:   "ocm.software/child",
						}},
					},
				}

				repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{desc})
				stored, err := repo.GetComponentVersion(ctx, componentName, Version1)
				Expect(err).ToNot(HaveOccurred())

				normalised, err := normalisation.Normalise(stored, v4alpha1.Algorithm)
				Expect(err).ToNot(HaveOccurred())
				signature, pubKey := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

				if sign {
					stored.Signatures = append(stored.Signatures, signature)
					Expect(repo.AddComponentVersion(ctx, stored)).To(Succeed())
				}
				if useWrongKey {
					_, pubKey = test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)
				}

				repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)
				configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
					test.SignatureVerification{
						Signature: signatureName,
						Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
						PublicKey: pubKey,
					})

				component := &v1alpha1.Component{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace.GetName(),
						Name:      ComponentObj,
					},
					Spec: v1alpha1.ComponentSpec{
						RepositoryRef: corev1.LocalObjectReference{Name: repositoryObj.GetName()},
						Component:     componentName,
						Version:       &v1alpha1.VersionSelector{Constraint: Version1},
						Interval:      metav1.Duration{Duration: time.Minute * 10},
						OCMConfig:     []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
					},
				}
				Expect(k8sClient.Create(ctx, component)).To(Succeed())
				defer test.DeleteObject(ctx, k8sClient, component)

				if failure != "" {
					test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, component, v1alpha1.GetComponentVersionFailedReason, failure)

					return
				}

				test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
					"Status.Component.Version": Version1,
				})
				Expect(events.All()).To(ContainElement(And(
					HavePrefix("Warning "),
					ContainSubstring("not safely digestible"),
					ContainSubstring("missing digest in componentReference for child:"+Version1),
				)))
			},
			Entry("signed with the configured key", true, false, ""),
			Entry("lacking the configured signature", false, false, "signature test-signature not found"),
			Entry("signed with another key", true, true, "signature verification failed for signature test-signature"),
		)

		It("verifies the signing of a component version using more than one signature", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component version for a secret")
			signatureNameSecret := "test-signature-secret"

			descSecret, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalisedSecret, err := normalisation.Normalise(descSecret, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signatureSecret, pubKeySecret := test.SignComponent(ctx, signatureNameSecret, signingv1alpha1.AlgorithmRSASSAPSS, normalisedSecret, pm)

			descSecret.Signatures = append(descSecret.Signatures, signatureSecret)
			Expect(repo.AddComponentVersion(ctx, descSecret)).To(Succeed())

			By("signing the component version for a value")
			signatureNameValue := "test-signature-value"

			descValue, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalisedValue, err := normalisation.Normalise(descValue, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signatureValue, pubKeyValue := test.SignComponent(ctx, signatureNameValue, signingv1alpha1.AlgorithmRSASSAPKCS1V15, normalisedValue, pm)

			descValue.Signatures = append(descValue.Signatures, signatureValue)
			Expect(repo.AddComponentVersion(ctx, descValue)).To(Succeed())

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config holding both verification configurations")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureNameSecret,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: pubKeySecret,
				},
				test.SignatureVerification{
					Signature: signatureNameValue,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPKCS1V15,
					PublicKey: pubKeyValue,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("fails to verify with two public keys under the same signature identity", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component with key A")
			signatureName := "test-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signature, pubKeyA := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

			desc.Signatures = append(desc.Signatures, signature)
			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("generating an unrelated key B for the same identity")
			_, pubKeyB := test.SignComponent(ctx, signatureName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config listing both keys under the same signature identity")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureName,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: pubKeyA,
				},
				test.SignatureVerification{
					Signature: signatureName,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: pubKeyB,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled successfully")
			test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, component,
				v1alpha1.GetComponentVersionFailedReason, "signature verification failed for signature "+signatureName)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("verifies a GPG-signed component version", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component with GPG")
			signatureName := "gpg-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signature, pubKey := test.SignComponentGPG(ctx, signatureName, normalised, pm)

			desc.Signatures = append(desc.Signatures, signature)
			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config with the matching GPG public key")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureName,
					Handler:   test.SignatureHandlerGPG,
					PublicKey: pubKey,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("fails to verify a GPG-signed component version with a mismatching public key", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component with GPG key A")
			signatureName := "gpg-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			signature, _ := test.SignComponentGPG(ctx, signatureName, normalised, pm)

			desc.Signatures = append(desc.Signatures, signature)
			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("generating an unrelated GPG key B")
			_, foreignPubKey := test.SignComponentGPG(ctx, signatureName, normalised, pm)

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config holding the wrong GPG public key")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: signatureName,
					Handler:   test.SignatureHandlerGPG,
					PublicKey: foreignPubKey,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has not been reconciled and reports the GPG verification error")
			test.WaitForNotReadyObjectWithMessage(ctx, k8sClient, component,
				v1alpha1.GetComponentVersionFailedReason, "gpg verify failed")

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("verifies a component version signed with both RSA and GPG", func(ctx SpecContext) {
			By("creating a component version")
			repo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("signing the component with RSA")
			rsaSigName := "rsa-signature"

			desc, err := repo.GetComponentVersion(ctx, componentName, Version1)
			Expect(err).ToNot(HaveOccurred())

			normalised, err := normalisation.Normalise(desc, v4alpha1.Algorithm)
			Expect(err).ToNot(HaveOccurred())
			rsaSig, rsaPubKey := test.SignComponent(ctx, rsaSigName, signingv1alpha1.AlgorithmRSASSAPSS, normalised, pm)
			desc.Signatures = append(desc.Signatures, rsaSig)

			By("signing the same component with GPG")
			gpgSigName := "gpg-signature"
			gpgSig, gpgPubKey := test.SignComponentGPG(ctx, gpgSigName, normalised, pm)
			desc.Signatures = append(desc.Signatures, gpgSig)

			Expect(repo.AddComponentVersion(ctx, desc)).To(Succeed())

			By("mocking an ocm repository")
			repositoryObj = test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			By("creating an ocm config verifying both signatures")
			configSecret := test.SetupSignatureVerificationConfig(ctx, k8sClient, namespace.GetName(), "signature-verification",
				test.SignatureVerification{
					Signature: rsaSigName,
					Algorithm: signingv1alpha1.AlgorithmRSASSAPSS,
					PublicKey: rsaPubKey,
				},
				test.SignatureVerification{
					Signature: gpgSigName,
					Handler:   test.SignatureHandlerGPG,
					PublicKey: gpgPubKey,
				})

			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: Version1},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
					OCMConfig: []v1alpha1.OCMConfiguration{test.SecretOCMConfiguration(configSecret)},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
			})

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})
	})

	Context("ocm config handling", func() {
		var (
			configs       []*corev1.ConfigMap
			secrets       []*corev1.Secret
			namespace     *corev1.Namespace
			repositoryObj *v1alpha1.Repository
			componentName string
		)

		BeforeEach(func(ctx SpecContext) {
			componentName = "ocm.software/test-component-" + test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)

			By("creating a component version")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{
								Name:    componentName,
								Version: Version1,
							},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			namespaceName := test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)
			namespace = &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: namespaceName,
				},
			}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())

			configs, secrets = createTestConfigsAndSecrets(ctx, namespace.GetName())

			By("mocking an ocm repository")
			repositoryName := "repository"
			repositoryObj = &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      repositoryName,
				},
				Spec: v1alpha1.RepositorySpec{
					RepositorySpec: &apiextensionsv1.JSON{
						Raw: specData,
					},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       secrets[0].Name,
								Namespace:  secrets[0].Namespace,
							},
						},
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       secrets[1].Name,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind: "Secret",
								Name: secrets[2].Name,
							},
							Policy: v1alpha1.ConfigurationPolicyPropagate,
						},
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "ConfigMap",
								Name:       configs[0].Name,
								Namespace:  configs[1].Namespace,
							},
						},
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "ConfigMap",
								Name:       configs[1].Name,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								Kind: "ConfigMap",
								Name: configs[2].Name,
							},
							Policy: v1alpha1.ConfigurationPolicyPropagate,
						},
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
			}

			Expect(k8sClient.Create(ctx, repositoryObj)).To(Succeed())

			repositoryObj.Status = v1alpha1.RepositoryStatus{
				EffectiveOCMConfig: []v1alpha1.OCMConfiguration{
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[0].Name,
							Namespace:  secrets[0].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[1].Name,
							Namespace:  secrets[1].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[2].Name,
							Namespace:  secrets[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[0].Name,
							Namespace:  configs[1].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[1].Name,
							Namespace:  secrets[1].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
					{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[2].Name,
							Namespace:  configs[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
				},
			}

			apimeta.SetStatusCondition(&repositoryObj.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.SucceededReason,
				Message: "ready",
			})
			Expect(k8sClient.Status().Update(ctx, repositoryObj)).To(Succeed())
		})

		AfterEach(func(ctx SpecContext) {
			By("make sure the repo is still ready")
			apimeta.SetStatusCondition(&repositoryObj.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.SucceededReason,
				Message: "ready",
			})
			Expect(k8sClient.Status().Update(ctx, repositoryObj)).To(Succeed())
			cleanupTestConfigsAndSecrets(ctx, configs, secrets)

			By("delete repository")
			Expect(k8sClient.Delete(ctx, repositoryObj)).To(Succeed())
			Eventually(func(ctx context.Context) error {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(repositoryObj), repositoryObj)
				if errors.IsNotFound(err) {
					return nil
				}
				if err != nil {
					return err
				}

				return fmt.Errorf("expected not-found error, but got none")
			}, "15s").WithContext(ctx).Should(Succeed())

			By("ensuring no components are left")
			Eventually(func(g Gomega, ctx SpecContext) {
				components := &v1alpha1.ComponentList{}
				g.Expect(k8sClient.List(ctx, components, client.InNamespace(namespace.GetName()))).To(Succeed())
				g.Expect(components.Items).To(BeEmpty())
			}, "15s").WithContext(ctx).Should(Succeed())
		})

		It("component resolves and propagates config from repository", func(ctx SpecContext) {
			By("creating a component")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: v1alpha1.GroupVersion.String(),
								Kind:       v1alpha1.KindRepository,
								Namespace:  namespace.GetName(),
								Name:       repositoryObj.GetName(),
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.0.0",
			})

			By("checking component's effective OCM config")
			Eventually(komega.Object(component), "15s").Should(
				HaveField("Status.EffectiveOCMConfig", ConsistOf(
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[0].Name,
							Namespace:  secrets[0].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[2].Name,
							Namespace:  secrets[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[0].Name,
							Namespace:  configs[0].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[2].Name,
							Namespace:  configs[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
				)),
			)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("component without ocmConfig inherits propagate entries from repository", func(ctx SpecContext) {
			By("creating a component without ocmConfig")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					Interval:  metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.0.0",
			})

			By("checking component inherited only propagate entries from repository")
			Eventually(komega.Object(component), "15s").Should(
				HaveField("Status.EffectiveOCMConfig", ConsistOf(
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[0].Name,
							Namespace:  secrets[0].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[2].Name,
							Namespace:  secrets[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[0].Name,
							Namespace:  configs[1].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "ConfigMap",
							Name:       configs[2].Name,
							Namespace:  configs[2].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyPropagate,
					},
				)),
			)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})

		It("component with explicit ocmConfig ignores parent repository config", func(ctx SpecContext) {
			By("creating a component with its own ocmConfig pointing directly at a secret")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{
						Name: repositoryObj.GetName(),
					},
					Component: componentName,
					Version:   &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "Secret",
								Name:       secrets[1].Name,
								Namespace:  secrets[1].Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
				Status: v1alpha1.ComponentStatus{},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("checking that the component has been reconciled successfully")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.0.0",
			})

			By("checking component uses only its own config, not the parent's")
			Eventually(komega.Object(component), "15s").Should(
				HaveField("Status.EffectiveOCMConfig", ConsistOf(
					v1alpha1.OCMConfiguration{
						NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
							APIVersion: corev1.SchemeGroupVersion.String(),
							Kind:       "Secret",
							Name:       secrets[1].Name,
							Namespace:  secrets[1].Namespace,
						},
						Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
					},
				)),
			)

			By("delete resources manually")
			test.DeleteObject(ctx, k8sClient, component)
		})
	})

	Context("custom versioning schemes", func() {
		var (
			namespace      *corev1.Namespace
			repositoryName string
			componentName  string
			ctfpath        string
		)

		BeforeEach(func(ctx SpecContext) {
			namespace = test.NamespaceForTest(ctx)
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			repositoryName = test.SanitizeNameForK8s(ctx.SpecReport().LeafNodeText)
			componentName = "ocm.software/calver-component"
			ctfpath = GinkgoT().TempDir()
		})

		AfterEach(func(ctx SpecContext) {
			Expect(k8sClient.Delete(ctx, namespace)).To(Succeed())
		})

		It("reconciles a component with a custom pattern scheme through a propagated versioning ocmConfig", func(ctx SpecContext) {
			By("populating a CTF repository with custom pattern and semver versions")
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "r10"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "r42"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "r100"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "1.0.0"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			By("creating a ConfigMap with a custom pattern scheme and loose-semver")
			versioningCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      "pattern-versioning",
				},
				Data: map[string]string{
					v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - name: release
    pattern: '^r(?P<num>\d+)$'
    comparisonGroups: [num]
  - builtin: loose-semver
`,
				},
			}
			Expect(k8sClient.Create(ctx, versioningCM)).To(Succeed())

			By("creating a Repository that propagates the versioning config")
			propagatedConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: corev1.SchemeGroupVersion.String(),
						Kind:       "ConfigMap",
						Name:       versioningCM.Name,
						Namespace:  versioningCM.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			repo := &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      repositoryName,
				},
				Spec: v1alpha1.RepositorySpec{
					RepositorySpec: &apiextensionsv1.JSON{Raw: specData},
					Interval:       metav1.Duration{Duration: time.Minute * 10},
					OCMConfig:      propagatedConfig,
				},
			}
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			repo.Status.EffectiveOCMConfig = propagatedConfig
			apimeta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.SucceededReason,
				Message: "ready",
			})
			Expect(k8sClient.Status().Update(ctx, repo)).To(Succeed())

			By("creating a Component selecting a custom pattern range via spec.version")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version: &v1alpha1.VersionSelector{
						Constraint: ">=r10 <r90",
						Filter:     `^r`,
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("verifying the component resolves to r42")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "r42",
			})

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("reports not ready on invalid versioning config", func(ctx SpecContext) {
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "1.0.0"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			invalidCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      "invalid-versioning",
				},
				Data: map[string]string{
					v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - builtin: does-not-exist
`,
				},
			}
			Expect(k8sClient.Create(ctx, invalidCM)).To(Succeed())

			repo := test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "ConfigMap",
								Name:       invalidCM.Name,
								Namespace:  invalidCM.Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetConfigurationFailedReason)

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("handles live versioning config changes under Deny and Allow downgrade policies", func(ctx SpecContext) {
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "1.0.0"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "2024.03.15"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      "live-versioning",
				},
				Data: map[string]string{
					v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - builtin: loose-semver
`,
				},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())

			repo := test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Constraint: "1.0.0"},
					OCMConfig: []v1alpha1.OCMConfiguration{
						{
							NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
								APIVersion: corev1.SchemeGroupVersion.String(),
								Kind:       "ConfigMap",
								Name:       cm.Name,
								Namespace:  cm.Namespace,
							},
							Policy: v1alpha1.ConfigurationPolicyDoNotPropagate,
						},
					},
					Interval: metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "1.0.0",
			})

			By("switching the ConfigMap to calver-full only and updating the constraint")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), cm)).To(Succeed())
				cm.Data[v1alpha1.OCMConfigKey] = `
type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - builtin: calver-full
`
				g.Expect(k8sClient.Update(ctx, cm)).To(Succeed())
			}).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(component), component)).To(Succeed())
				component.Spec.Version = &v1alpha1.VersionSelector{Constraint: ">=2024.01.01"}
				g.Expect(k8sClient.Update(ctx, component)).To(Succeed())
			}).Should(Succeed())

			By("verifying Ready=False under default Deny because 1.0.0 is invalid under calver-full")
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.CheckVersionFailedReason)

			By("setting downgradePolicy=Allow to migrate to 2024.03.15")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(component), component)).To(Succeed())
				component.Spec.DowngradePolicy = v1alpha1.DowngradePolicyAllow
				g.Expect(k8sClient.Update(ctx, component)).To(Succeed())
			}).Should(Succeed())

			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "2024.03.15",
			})

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("enforces CRD CEL mutual exclusion between version and semver", func(ctx SpecContext) {
			baseSpec := func() v1alpha1.ComponentSpec {
				return v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: "some-repo"},
					Component:     componentName,
					Interval:      metav1.Duration{Duration: time.Minute * 10},
				}
			}

			By("rejecting both spec.version and spec.semver")
			both := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-both"},
				Spec:       baseSpec(),
			}
			both.Spec.Version = &v1alpha1.VersionSelector{Constraint: ">=1.0.0"}
			both.Spec.Semver = ">=1.0.0" //nolint:staticcheck // testing CEL rejection of deprecated field
			Expect(k8sClient.Create(ctx, both)).To(MatchError(ContainSubstring("exactly one of semver or version must be specified")))

			By("rejecting spec.version with spec.semverFilter")
			mixedFilter := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-mixed-filter"},
				Spec:       baseSpec(),
			}
			mixedFilter.Spec.Version = &v1alpha1.VersionSelector{Constraint: ">=1.0.0"}
			mixedFilter.Spec.SemverFilter = `^1\.` //nolint:staticcheck // testing CEL rejection of deprecated field
			Expect(k8sClient.Create(ctx, mixedFilter)).To(MatchError(ContainSubstring("semverFilter can only be set together with semver")))

			By("rejecting empty spec.version")
			emptyVer := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-empty-version"},
				Spec:       baseSpec(),
			}
			emptyVer.Spec.Version = &v1alpha1.VersionSelector{}
			Expect(k8sClient.Create(ctx, emptyVer)).To(MatchError(ContainSubstring("exactly one of constraint or alias must be specified")))

			By("rejecting both spec.version.constraint and spec.version.alias")
			bothSelector := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-both-selector"},
				Spec:       baseSpec(),
			}
			bothSelector.Spec.Version = &v1alpha1.VersionSelector{Constraint: ">=1.0.0", Alias: "prod"}
			Expect(k8sClient.Create(ctx, bothSelector)).To(MatchError(ContainSubstring("exactly one of constraint or alias must be specified")))

			By("rejecting spec.version.alias with spec.version.filter")
			aliasFilter := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-alias-filter"},
				Spec:       baseSpec(),
			}
			aliasFilter.Spec.Version = &v1alpha1.VersionSelector{Alias: "prod", Filter: `^1\.`}
			Expect(k8sClient.Create(ctx, aliasFilter)).To(MatchError(ContainSubstring("filter can only be set together with constraint")))

			By("rejecting invalid OCI tag syntax in spec.version.alias")
			for _, badAlias := range []string{"-prod", "prod+1", "env/prod", strings.Repeat("a", 129)} {
				bad := &v1alpha1.Component{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-bad-alias"},
					Spec:       baseSpec(),
				}
				bad.Spec.Version = &v1alpha1.VersionSelector{Alias: badAlias}
				Expect(k8sClient.Create(ctx, bad)).To(HaveOccurred(), "expected alias %q to be rejected by CRD schema", badAlias)
			}

			By("rejecting neither spec.version nor spec.semver")
			neither := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace.GetName(), Name: "cel-neither"},
				Spec:       baseSpec(),
			}
			Expect(k8sClient.Create(ctx, neither)).To(MatchError(ContainSubstring("exactly one of semver or version must be specified")))
		})

		It("resolves an alias follows moves and enforces downgrade policy", func(ctx SpecContext) {
			ociRepo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: Version1},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: Version2},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, Version1, "prod")).To(Succeed())

			repo := test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: "prod"},
					Interval:      metav1.Duration{Duration: time.Second},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			By("verifying initial alias resolution records concrete version and alias")
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
				"Status.Component.Alias":   "prod",
			})

			By("moving alias forward to Version2")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, Version2, "prod")).To(Succeed())
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version2,
				"Status.Component.Alias":   "prod",
			})

			By("moving alias backward to Version1 under default Deny policy")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, Version1, "prod")).To(Succeed())
			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.CheckVersionFailedReason)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(component), component)).To(Succeed())
			Expect(component.Status.Component.Version).To(Equal(Version2))
			Expect(component.Status.Component.Alias).To(Equal("prod"))

			By("allowing downgrade via downgradePolicy=Allow")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(component), component)).To(Succeed())
				component.Spec.DowngradePolicy = v1alpha1.DowngradePolicyAllow
				g.Expect(k8sClient.Update(ctx, component)).To(Succeed())
			}).Should(Succeed())

			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
				"Status.Component.Alias":   "prod",
			})

			By("switching back to spec.version.constraint clears status.component.alias")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(component), component)).To(Succeed())
				component.Spec.Version = &v1alpha1.VersionSelector{Constraint: Version2}
				g.Expect(k8sClient.Update(ctx, component)).To(Succeed())
			}).Should(Succeed())

			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version2,
				"Status.Component.Alias":   "",
			})

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("reports not ready for a missing alias and recovers once the alias exists", func(ctx SpecContext) {
			ociRepo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: Version1},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			repo := test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: "prod"},
					Interval:      metav1.Duration{Duration: time.Second},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.GetComponentVersionFailedReason)

			By("adding the missing alias so reconciliation recovers")
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, Version1, "prod")).To(Succeed())
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": Version1,
				"Status.Component.Alias":   "prod",
			})

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("rejects an alias that is a valid version under the effective versioning registry", func(ctx SpecContext) {
			_, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: Version1},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})

			repo := test.SetupRepositoryWithSpecData(ctx, k8sClient, namespace.GetName(), repositoryName, specData)

			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: Version1},
					Interval:      metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())

			test.WaitForNotReadyObject(ctx, k8sClient, component, v1alpha1.CheckVersionFailedReason)

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, repo)
		})

		It("resolves aliases over custom versioning schemes and rejects versions outside configured schemes", func(ctx SpecContext) {
			ociRepo, specData := test.SetupCTFComponentVersionRepository(ctx, ctfpath, []*descruntime.Descriptor{
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "2024.03.15"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "2024.06.01"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
				{
					Component: descruntime.Component{
						ComponentMeta: descruntime.ComponentMeta{
							ObjectMeta: descruntime.ObjectMeta{Name: componentName, Version: "1.0.0"},
						},
						Provider: descruntime.Provider{Name: "ocm.software"},
					},
				},
			})
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "2024.03.15", "prod")).To(Succeed())
			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "1.0.0", "legacy")).To(Succeed())

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      "calver-alias-versioning",
				},
				Data: map[string]string{
					v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
configurations:
- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - builtin: calver-full
`,
				},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())

			propagatedConfig := []v1alpha1.OCMConfiguration{
				{
					NamespacedObjectKindReference: v1alpha1.NamespacedObjectKindReference{
						APIVersion: corev1.SchemeGroupVersion.String(),
						Kind:       "ConfigMap",
						Name:       cm.Name,
						Namespace:  cm.Namespace,
					},
					Policy: v1alpha1.ConfigurationPolicyPropagate,
				},
			}
			repo := &v1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      repositoryName,
				},
				Spec: v1alpha1.RepositorySpec{
					RepositorySpec: &apiextensionsv1.JSON{Raw: specData},
					Interval:       metav1.Duration{Duration: time.Minute * 10},
					OCMConfig:      propagatedConfig,
				},
			}
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			repo.Status.EffectiveOCMConfig = propagatedConfig
			apimeta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ReadyCondition,
				Status:  metav1.ConditionTrue,
				Reason:  v1alpha1.SucceededReason,
				Message: "ready",
			})
			Expect(k8sClient.Status().Update(ctx, repo)).To(Succeed())

			By("resolving alias prod to CalVer 2024.03.15 and following move to 2024.06.01")
			component := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj,
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: "prod"},
					Interval:      metav1.Duration{Duration: time.Second},
				},
			}
			Expect(k8sClient.Create(ctx, component)).To(Succeed())
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "2024.03.15",
				"Status.Component.Alias":   "prod",
			})

			Expect(ociRepo.AddComponentVersionAlias(ctx, componentName, "2024.06.01", "prod")).To(Succeed())
			test.WaitForReadyObject(ctx, k8sClient, component, map[string]any{
				"Status.Component.Version": "2024.06.01",
				"Status.Component.Alias":   "prod",
			})

			By("rejecting alias legacy whose resolved version 1.0.0 is invalid under calver-full")
			legacyComponent := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj + "-legacy",
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: "legacy"},
					Interval:      metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, legacyComponent)).To(Succeed())
			test.WaitForNotReadyObject(ctx, k8sClient, legacyComponent, v1alpha1.CheckVersionFailedReason)

			By("rejecting a CalVer version used as an alias name")
			calverAsAlias := &v1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.GetName(),
					Name:      ComponentObj + "-calver-alias",
				},
				Spec: v1alpha1.ComponentSpec{
					RepositoryRef: corev1.LocalObjectReference{Name: repo.GetName()},
					Component:     componentName,
					Version:       &v1alpha1.VersionSelector{Alias: "2024.03.15"},
					Interval:      metav1.Duration{Duration: time.Minute * 10},
				},
			}
			Expect(k8sClient.Create(ctx, calverAsAlias)).To(Succeed())
			test.WaitForNotReadyObject(ctx, k8sClient, calverAsAlias, v1alpha1.CheckVersionFailedReason)

			test.DeleteObject(ctx, k8sClient, component)
			test.DeleteObject(ctx, k8sClient, legacyComponent)
			test.DeleteObject(ctx, k8sClient, calverAsAlias)
			test.DeleteObject(ctx, k8sClient, repo)
		})
	})
})

func createTestConfigsAndSecrets(ctx context.Context, namespace string) (configs []*corev1.ConfigMap, secrets []*corev1.Secret) {
	const (
		Config1 = "config1"
		Config2 = "config2"
		Config3 = "config3"

		Secret1 = "secret1"
		Secret2 = "secret2"
		Secret3 = "secret3"
	)

	By("setup configs")
	config1 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Config1,
		},
		Data: map[string]string{
			v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
sets:
  set1:
    description: set1
    configurations:
    - type: credentials.config.ocm.software
      consumers:
      - identity:
          type: MavenRepository
          hostname: example.com
          pathprefix: path/ocm
        credentials:
        - type: Credentials
          properties:
            username: testuser1
            password: testpassword1 
`,
		},
	}
	configs = append(configs, config1)
	Expect(k8sClient.Create(ctx, config1)).To(Succeed())

	config2 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Config2,
		},
		Data: map[string]string{
			v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
sets:
  set2:
    description: set2
    configurations:
    - type: credentials.config.ocm.software
      consumers:
      - identity:
          type: MavenRepository
          hostname: example.com
          pathprefix: path/ocm
        credentials:
        - type: Credentials
          properties:
            username: testuser1
            password: testpassword1 
`,
		},
	}
	configs = append(configs, config2)
	Expect(k8sClient.Create(ctx, config2)).To(Succeed())

	config3 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Config3,
		},
		Data: map[string]string{
			v1alpha1.OCMConfigKey: `
type: generic.config.ocm.software/v1
sets:
  set3:
    description: set3
    configurations:
    - type: credentials.config.ocm.software
      consumers:
      - identity:
          type: MavenRepository
          hostname: example.com
          pathprefix: path/ocm
        credentials:
        - type: Credentials
          properties:
            username: testuser1
            password: testpassword1 
`,
		},
	}
	configs = append(configs, config3)
	Expect(k8sClient.Create(ctx, config3)).To(Succeed())

	By("setup secrets")
	secret1 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Secret1,
		},
		Data: map[string][]byte{
			v1alpha1.OCMConfigKey: []byte(`
type: credentials.config.ocm.software
consumers:
- identity:
    type: MavenRepository
    hostname: example.com
    pathprefix: path1
  credentials:
  - type: Credentials
    properties:
      username: testuser1
      password: testpassword1
`),
		},
	}
	secrets = append(secrets, secret1)
	Expect(k8sClient.Create(ctx, secret1)).To(Succeed())

	secret2 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Secret2,
		},
		Data: map[string][]byte{
			v1alpha1.OCMConfigKey: []byte(`
type: credentials.config.ocm.software
consumers:
- identity:
    type: MavenRepository
    hostname: example.com
    pathprefix: path2
  credentials:
  - type: Credentials
    properties:
      username: testuser2
      password: testpassword2
`),
		},
	}
	secrets = append(secrets, secret2)
	Expect(k8sClient.Create(ctx, secret2)).To(Succeed())

	secret3 := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      Secret3,
		},
		Data: map[string][]byte{
			v1alpha1.OCMConfigKey: []byte(`
type: credentials.config.ocm.software
consumers:
- identity:
    type: MavenRepository
    hostname: example.com
    pathprefix: path3
  credentials:
  - type: Credentials
    properties:
      username: testuser3
      password: testpassword3
`),
		},
	}
	secrets = append(secrets, &secret3)
	Expect(k8sClient.Create(ctx, &secret3)).To(Succeed())

	return configs, secrets
}

func cleanupTestConfigsAndSecrets(ctx context.Context, configs []*corev1.ConfigMap, secrets []*corev1.Secret) {
	for _, config := range configs {
		Expect(k8sClient.Delete(ctx, config)).To(Succeed())
	}
	for _, secret := range secrets {
		Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
	}
}
