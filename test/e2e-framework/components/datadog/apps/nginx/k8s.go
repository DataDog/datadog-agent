// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package nginx

import (
	"strconv"

	"github.com/Masterminds/semver/v3"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	appsv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	autoscalingv2 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/autoscaling/v2"
	autoscalingv2beta2 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/autoscaling/v2beta2"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	policyv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/policy/v1"
	policyv1beta1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/policy/v1beta1"
	rbacv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/rbac/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils/kubeutils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/nginx/k8s"
	componentskube "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/argorollouts"
)

const defaultWorkerProcesses = "auto"

// K8sAppOption configures the Kubernetes nginx workload.
type K8sAppOption func(*k8sAppOptions)

type k8sAppOptions struct {
	workerProcesses           string
	withoutDatadogAnnotations bool
}

// WithWorkerProcesses overrides the nginx worker_processes directive.
func WithWorkerProcesses(workerProcesses string) K8sAppOption {
	return func(opts *k8sAppOptions) {
		opts.workerProcesses = workerProcesses
	}
}

// WithoutDatadogAnnotations disables the default Datadog Autodiscovery annotations on the Nginx Deployment and Service.
func WithoutDatadogAnnotations() K8sAppOption {
	return func(opts *k8sAppOptions) {
		opts.withoutDatadogAnnotations = true
	}
}

func nginxConfFromPort(port int, workerProcesses string) string {
	if workerProcesses == "" {
		workerProcesses = defaultWorkerProcesses
	}

	return `
worker_processes  ` + workerProcesses + `;
events {
    worker_connections  4096;
}
http {
    server {
        listen [::]:` + strconv.Itoa(port) + ` ipv6only=off reuseport fastopen=32 default_server;

        location /nginx_status {
          stub_status on;
          access_log  /dev/stdout;
          allow all;
        }
    }
}
`
}

// K8sAppDefinition defines a Kubernetes application, with a deployment, a service, a pod disruption budget and an HPA.
// It also creates a DatadogMetric and an HPA if dependsOnCrd is not nil.
func K8sAppDefinition(e config.Env, kubeProvider *kubernetes.Provider, namespace string, nginxPort int, runtimeClass string, withDatadogAutoscaling bool, opts ...pulumi.ResourceOption) (*componentskube.Workload, error) {
	return K8sAppDefinitionWithOptions(e, kubeProvider, namespace, nginxPort, runtimeClass, withDatadogAutoscaling, nil, opts...)
}

// K8sAppDefinitionWithOptions defines a Kubernetes nginx application with additional app options.
func K8sAppDefinitionWithOptions(e config.Env, kubeProvider *kubernetes.Provider, namespace string, nginxPort int, runtimeClass string, withDatadogAutoscaling bool, appOptions []K8sAppOption, opts ...pulumi.ResourceOption) (*componentskube.Workload, error) {
	opts = append(opts, pulumi.Provider(kubeProvider), pulumi.Parent(kubeProvider), pulumi.DeletedWith(kubeProvider))

	config := k8sAppOptions{}
	for _, opt := range appOptions {
		opt(&config)
	}

	k8sComponent := &componentskube.Workload{}
	// The pulumi component resource names need to be unique. We adopt a naming convention of `namespace/componentName`.
	if err := e.Ctx().RegisterComponentResource("dd:apps", namespace+"/nginx", k8sComponent, opts...); err != nil {
		return nil, err
	}

	kubeVersion, err := semver.NewVersion(utils.ParseKubernetesVersion(e.KubernetesVersion()))
	if err != nil {
		return nil, err
	}

	opts = append(opts, pulumi.Parent(k8sComponent))

	ns, err := corev1.NewNamespace(e.Ctx(), namespace, &corev1.NamespaceArgs{
		Metadata: metav1.ObjectMetaArgs{
			Name: pulumi.String(namespace),
			Labels: pulumi.StringMap{
				"related_team": pulumi.String("contp"),
				"related_org":  pulumi.String("agent-org"),
			},
			Annotations: pulumi.StringMap{
				"related_email": pulumi.String("team-container-platform@datadoghq.com"),
			},
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	opts = append(opts, utils.PulumiDependsOn(ns))

	// openshift requires a non-default service account tighted to the privileged scc
	sa, err := corev1.NewServiceAccount(e.Ctx(), namespace+"/nginx-sa", &corev1.ServiceAccountArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.StringPtr("nginx-sa"),
			Namespace: pulumi.StringPtr(namespace),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	// create a clusterRoleBinding to bind the new service account with the existing privileged scc
	if _, err := rbacv1.NewRoleBinding(e.Ctx(), namespace+"/nginx-scc-binding", &rbacv1.RoleBindingArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("nginx-scc-binding"),
			Namespace: pulumi.StringPtr(namespace),
		},
		RoleRef: &rbacv1.RoleRefArgs{
			ApiGroup: pulumi.String("rbac.authorization.k8s.io"),
			Kind:     pulumi.String("ClusterRole"),
			Name:     pulumi.String("system:openshift:scc:restricted-v2"),
		},
		Subjects: rbacv1.SubjectArray{
			rbacv1.SubjectArgs{
				Kind:      pulumi.String("ServiceAccount"),
				Name:      sa.Metadata.Name().Elem(),
				Namespace: pulumi.String(namespace),
			},
		},
	}, opts...); err != nil {
		return nil, err
	}

	cm, err := corev1.NewConfigMap(e.Ctx(), namespace+"/nginx", &corev1.ConfigMapArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("nginx"),
			Namespace: pulumi.String(namespace),
			Labels: pulumi.StringMap{
				"app": pulumi.String("nginx"),
			},
		},
		Data: pulumi.StringMap{
			"nginx.conf": pulumi.String(nginxConfFromPort(nginxPort, config.workerProcesses)),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	var imagePullSecrets corev1.LocalObjectReferenceArray
	if e.ImagePullRegistry() != "" {
		imgPullSecret, err := kubeutils.NewImagePullSecret(e, namespace, opts...)
		if err != nil {
			return nil, err
		}
		imagePullSecrets = append(imagePullSecrets, corev1.LocalObjectReferenceArgs{
			Name: imgPullSecret.Metadata.Name(),
		})
	}

	deploymentModifiers := []k8s.DeploymentModifier{
		k8s.WithRuntimeClass(runtimeClass),
		k8s.WithServiceAccount(sa),
		k8s.WithConfigMap(),
		k8s.WithImagePullSecrets(imagePullSecrets),
		// Mapped to `service` by test/new-e2e/tests/containers/values.yaml
		k8s.WithAnnotations(map[string]string{"x-service-name": "nginx-from-annotation"}),
	}
	if config.withoutDatadogAnnotations {
		deploymentModifiers = append(deploymentModifiers, k8s.WithoutDatadogAnnotations())
	}
	nginxManifest, err := k8s.NewNginxDeploymentManifest(e, namespace, nginxPort, deploymentModifiers...)
	if err != nil {
		return nil, err
	}

	if _, err := appsv1.NewDeployment(e.Ctx(), namespace+"/nginx", nginxManifest, append(opts, utils.PulumiDependsOn(cm))...); err != nil {
		return nil, err
	}

	// In versions older than 1.21.0, we should use policyv1beta1
	kubeThresholdVersion, _ := semver.NewVersion("1.21.0")

	if kubeVersion.Compare(kubeThresholdVersion) < 0 {
		if _, err := policyv1beta1.NewPodDisruptionBudget(e.Ctx(), namespace+"/nginx", &policyv1beta1.PodDisruptionBudgetArgs{
			Metadata: &metav1.ObjectMetaArgs{
				Name:      pulumi.String("nginx"),
				Namespace: pulumi.String(namespace),
				Labels: pulumi.StringMap{
					"app": pulumi.String("nginx"),
				},
			},
			Spec: &policyv1beta1.PodDisruptionBudgetSpecArgs{
				MaxUnavailable: pulumi.Int(1),
				Selector: &metav1.LabelSelectorArgs{
					MatchLabels: pulumi.StringMap{
						"app": pulumi.String("nginx"),
					},
				},
			},
		}, opts...); err != nil {
			return nil, err
		}
	} else {
		if _, err := policyv1.NewPodDisruptionBudget(e.Ctx(), namespace+"/nginx", &policyv1.PodDisruptionBudgetArgs{
			Metadata: &metav1.ObjectMetaArgs{
				Name:      pulumi.String("nginx"),
				Namespace: pulumi.String(namespace),
				Labels: pulumi.StringMap{
					"app": pulumi.String("nginx"),
				},
			},
			Spec: &policyv1.PodDisruptionBudgetSpecArgs{
				MaxUnavailable: pulumi.Int(1),
				Selector: &metav1.LabelSelectorArgs{
					MatchLabels: pulumi.StringMap{
						"app": pulumi.String("nginx"),
					},
				},
			},
		}, opts...); err != nil {
			return nil, err
		}
	}

	if withDatadogAutoscaling && e.AgentDeploy() {
		ddm, err := apiextensions.NewCustomResource(e.Ctx(), namespace+"/nginx", &apiextensions.CustomResourceArgs{
			ApiVersion: pulumi.String("datadoghq.com/v1alpha1"),
			Kind:       pulumi.String("DatadogMetric"),
			Metadata: &metav1.ObjectMetaArgs{
				Name:      pulumi.String("nginx"),
				Namespace: pulumi.String(namespace),
				Labels: pulumi.StringMap{
					"app": pulumi.String("nginx"),
				},
			},
			OtherFields: map[string]interface{}{
				"spec": pulumi.Map{
					"query": pulumi.Sprintf("avg:nginx.net.request_per_s{kube_cluster_name:%%%%tag_kube_cluster_name%%%%,kube_namespace:%s,kube_deployment:nginx}.rollup(60)", namespace),
				},
			},
		}, opts...)
		if err != nil {
			return nil, err
		}

		// In versions older than 1.23.0, we should use autoscalingv2beta2
		kubeThresholdVersion, _ = semver.NewVersion("1.23.0")

		if kubeVersion.Compare(kubeThresholdVersion) < 0 {
			if _, err := autoscalingv2beta2.NewHorizontalPodAutoscaler(e.Ctx(), namespace+"/nginx", &autoscalingv2beta2.HorizontalPodAutoscalerArgs{
				Metadata: &metav1.ObjectMetaArgs{
					Name:      pulumi.String("nginx"),
					Namespace: pulumi.String(namespace),
					Labels: pulumi.StringMap{
						"app": pulumi.String("nginx"),
					},
				},
				Spec: &autoscalingv2beta2.HorizontalPodAutoscalerSpecArgs{
					MinReplicas: pulumi.Int(1),
					MaxReplicas: pulumi.Int(5),
					ScaleTargetRef: &autoscalingv2beta2.CrossVersionObjectReferenceArgs{
						ApiVersion: pulumi.String("apps/v1"),
						Kind:       pulumi.String("Deployment"),
						Name:       pulumi.String("nginx"),
					},
					Metrics: &autoscalingv2beta2.MetricSpecArray{
						&autoscalingv2beta2.MetricSpecArgs{
							Type: pulumi.String("External"),
							External: &autoscalingv2beta2.ExternalMetricSourceArgs{
								Metric: &autoscalingv2beta2.MetricIdentifierArgs{
									Name: pulumi.String("datadogmetric@" + namespace + ":nginx"),
								},
								Target: &autoscalingv2beta2.MetricTargetArgs{
									Type:  pulumi.String("Value"),
									Value: pulumi.StringPtr("10"),
								},
							},
						},
					},
					Behavior: &autoscalingv2beta2.HorizontalPodAutoscalerBehaviorArgs{
						ScaleDown: &autoscalingv2beta2.HPAScalingRulesArgs{
							StabilizationWindowSeconds: pulumi.IntPtr(0),
						},
					},
				},
			}, append(opts, utils.PulumiDependsOn(ddm))...); err != nil {
				return nil, err
			}
		} else {
			if _, err := autoscalingv2.NewHorizontalPodAutoscaler(e.Ctx(), namespace+"/nginx", &autoscalingv2.HorizontalPodAutoscalerArgs{
				Metadata: &metav1.ObjectMetaArgs{
					Name:      pulumi.String("nginx"),
					Namespace: pulumi.String(namespace),
					Labels: pulumi.StringMap{
						"app": pulumi.String("nginx"),
					},
				},
				Spec: &autoscalingv2.HorizontalPodAutoscalerSpecArgs{
					MinReplicas: pulumi.Int(1),
					MaxReplicas: pulumi.Int(5),
					ScaleTargetRef: &autoscalingv2.CrossVersionObjectReferenceArgs{
						ApiVersion: pulumi.String("apps/v1"),
						Kind:       pulumi.String("Deployment"),
						Name:       pulumi.String("nginx"),
					},
					Metrics: &autoscalingv2.MetricSpecArray{
						&autoscalingv2.MetricSpecArgs{
							Type: pulumi.String("External"),
							External: &autoscalingv2.ExternalMetricSourceArgs{
								Metric: &autoscalingv2.MetricIdentifierArgs{
									Name: pulumi.String("datadogmetric@" + namespace + ":nginx"),
								},
								Target: &autoscalingv2.MetricTargetArgs{
									Type:  pulumi.String("Value"),
									Value: pulumi.StringPtr("10"),
								},
							},
						},
					},
					Behavior: &autoscalingv2.HorizontalPodAutoscalerBehaviorArgs{
						ScaleDown: &autoscalingv2.HPAScalingRulesArgs{
							StabilizationWindowSeconds: pulumi.IntPtr(0),
						},
					},
				},
			}, append(opts, utils.PulumiDependsOn(ddm))...); err != nil {
				return nil, err
			}
		}

		if _, err := apiextensions.NewCustomResource(e.Ctx(), namespace+"/nginx", &apiextensions.CustomResourceArgs{
			ApiVersion: pulumi.String("autoscaling.k8s.io/v1"),
			Kind:       pulumi.String("VerticalPodAutoscaler"),
			Metadata: &metav1.ObjectMetaArgs{
				Name:      pulumi.String("nginx"),
				Namespace: pulumi.String(namespace),
				Labels: pulumi.StringMap{
					"app": pulumi.String("nginx"),
				},
			},
			OtherFields: map[string]interface{}{
				"spec": pulumi.Map{
					"targetRef": pulumi.Map{
						"apiVersion": pulumi.String("apps/v1"),
						"kind":       pulumi.String("Deployment"),
						"name":       pulumi.String("nginx"),
					},
					"updatePolicy": pulumi.Map{
						"updateMode": pulumi.String("Auto"),
					},
				},
			},
		}, opts...); err != nil {
			return nil, err
		}
	}

	serviceManifest := k8s.NewNginxServiceManifest(namespace, nginxPort)
	if config.withoutDatadogAnnotations {
		if err := k8s.WithoutDatadogServiceAnnotations(serviceManifest); err != nil {
			return nil, err
		}
	}
	if _, err := corev1.NewService(e.Ctx(), namespace+"/nginx", serviceManifest, opts...); err != nil {
		return nil, err
	}

	nginxQueryManifest, err := k8s.NewNginxQueryDeploymentManifest(e, namespace, k8s.WithImagePullSecrets(imagePullSecrets))
	if err != nil {
		return nil, err
	}

	if _, err := appsv1.NewDeployment(e.Ctx(), namespace+"/nginx-query", nginxQueryManifest, opts...); err != nil {
		return nil, err
	}

	return k8sComponent, nil
}

// K8sRolloutAppDefinition only creates a rollout workload for a Kubernetes application.
func K8sRolloutAppDefinition(e config.Env, kubeProvider *kubernetes.Provider, namespace string, nginxPort int, opts ...pulumi.ResourceOption) (*componentskube.Workload, error) {
	opts = append(opts, pulumi.Provider(kubeProvider), pulumi.Parent(kubeProvider), pulumi.DeletedWith(kubeProvider))

	k8sComponent := &componentskube.Workload{}
	if err := e.Ctx().RegisterComponentResource("dd:apps", namespace+"/nginx", k8sComponent, opts...); err != nil {
		return nil, err
	}

	opts = append(opts, pulumi.Parent(k8sComponent))

	ns, err := corev1.NewNamespace(e.Ctx(), namespace, &corev1.NamespaceArgs{
		Metadata: metav1.ObjectMetaArgs{
			Name: pulumi.String(namespace),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	opts = append(opts, utils.PulumiDependsOn(ns))

	// openshift requires a non-default service account tighted to the privileged scc
	sa, err := corev1.NewServiceAccount(e.Ctx(), namespace+"/nginx-sa", &corev1.ServiceAccountArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.StringPtr("nginx-sa"),
			Namespace: pulumi.StringPtr(namespace),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	// create a clusterRoleBinding to bind the new service account with the existing privileged scc
	if _, err := rbacv1.NewRoleBinding(e.Ctx(), namespace+"/nginx-scc-binding", &rbacv1.RoleBindingArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("nginx-scc-binding"),
			Namespace: pulumi.StringPtr(namespace),
		},
		RoleRef: &rbacv1.RoleRefArgs{
			ApiGroup: pulumi.String("rbac.authorization.k8s.io"),
			Kind:     pulumi.String("ClusterRole"),
			Name:     pulumi.String("system:openshift:scc:restricted-v2"),
		},
		Subjects: rbacv1.SubjectArray{
			rbacv1.SubjectArgs{
				Kind:      pulumi.String("ServiceAccount"),
				Name:      sa.Metadata.Name().Elem(),
				Namespace: pulumi.String(namespace),
			},
		},
	}, opts...); err != nil {
		return nil, err
	}

	cm, err := corev1.NewConfigMap(e.Ctx(), namespace+"/nginx", &corev1.ConfigMapArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("nginx"),
			Namespace: pulumi.String(namespace),
			Labels: pulumi.StringMap{
				"app": pulumi.String("nginx"),
			},
		},
		Data: pulumi.StringMap{
			"nginx.conf": pulumi.String(nginxConfFromPort(nginxPort, "")),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	var rolloutImagePullSecrets corev1.LocalObjectReferenceArray
	if e.ImagePullRegistry() != "" {
		imgPullSecret, err := kubeutils.NewImagePullSecret(e, namespace, opts...)
		if err != nil {
			return nil, err
		}
		rolloutImagePullSecrets = append(rolloutImagePullSecrets, corev1.LocalObjectReferenceArgs{
			Name: imgPullSecret.Metadata.Name(),
		})
	}

	err = argorollouts.RolloutFromDeployment(e.Ctx(), namespace+"/nginx", &appsv1.DeploymentArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("nginx-rollout"),
			Namespace: pulumi.String(namespace),
			Labels: pulumi.StringMap{
				"app": pulumi.String("nginx-rollout"),
			},
		},
		Spec: &appsv1.DeploymentSpecArgs{
			Replicas: pulumi.Int(1),
			Selector: &metav1.LabelSelectorArgs{
				MatchLabels: pulumi.StringMap{
					"app": pulumi.String("nginx"),
				},
			},
			Template: &corev1.PodTemplateSpecArgs{
				Metadata: &metav1.ObjectMetaArgs{
					Labels: pulumi.StringMap{
						"app": pulumi.String("nginx"),
					},
				},
				Spec: &corev1.PodSpecArgs{
					ImagePullSecrets: rolloutImagePullSecrets,
					Containers: &corev1.ContainerArray{
						&corev1.ContainerArgs{
							Name:  pulumi.String("nginx"),
							Image: pulumi.String(apps.Image(e, "apps-nginx-server")),
							Ports: &corev1.ContainerPortArray{
								&corev1.ContainerPortArgs{
									Name:          pulumi.String("http"),
									ContainerPort: pulumi.Int(nginxPort),
									Protocol:      pulumi.String("TCP"),
								},
							},
							VolumeMounts: &corev1.VolumeMountArray{
								&corev1.VolumeMountArgs{
									Name:      pulumi.String("conf"),
									MountPath: pulumi.String("/etc/nginx/nginx.conf"),
									SubPath:   pulumi.String("nginx.conf"),
								},
								&corev1.VolumeMountArgs{
									Name:      pulumi.String("cache"),
									MountPath: pulumi.String("/var/cache/nginx"),
								},
								&corev1.VolumeMountArgs{
									Name:      pulumi.String("var-run"),
									MountPath: pulumi.String("/var/run"),
								},
							},
						},
					},
					ServiceAccount: sa.Metadata.Name(),
					Volumes: &corev1.VolumeArray{
						&corev1.VolumeArgs{
							Name: pulumi.String("conf"),
							ConfigMap: &corev1.ConfigMapVolumeSourceArgs{
								Name: pulumi.String("nginx"),
							},
						},
						&corev1.VolumeArgs{
							Name:     pulumi.String("cache"),
							EmptyDir: &corev1.EmptyDirVolumeSourceArgs{},
						},
						&corev1.VolumeArgs{
							Name:     pulumi.String("var-run"),
							EmptyDir: &corev1.EmptyDirVolumeSourceArgs{},
						},
					},
				},
			},
		},
	}, append(opts, utils.PulumiDependsOn(cm))...)
	if err != nil {
		return nil, err
	}

	return k8sComponent, nil
}
