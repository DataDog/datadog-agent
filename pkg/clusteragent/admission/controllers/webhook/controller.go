// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package webhook

import (
	"context"
	"fmt"
	"strings"
	"time"

	admiv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic/dynamicinformer"
	admissioninformers "k8s.io/client-go/informers/admissionregistration/v1"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	admissionlisters "k8s.io/client-go/listers/admissionregistration/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/metrics"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	clusterspot "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster/spot"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	rcclient "github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/certificate"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Controller is responsible for watching the TLS certificate stored
// in a Secret and reconciling the webhook configuration based on it.
// It uses the admissionregistration/v1 API.
type Controller struct {
	clientSet                  kubernetes.Interface
	config                     Config
	secretsLister              corelisters.SecretLister
	secretsSynced              cache.InformerSynced
	validatingWebhooksInformer cache.SharedIndexInformer
	validatingWebhooksLister   admissionlisters.ValidatingWebhookConfigurationLister
	validatingWebhooksSynced   cache.InformerSynced
	validatingWebhookTemplates []admiv1.ValidatingWebhook
	mutatingWebhooksLister     admissionlisters.MutatingWebhookConfigurationLister
	mutatingWebhooksSynced     cache.InformerSynced
	mutatingWebhookTemplates   []admiv1.MutatingWebhook
	queue                      workqueue.TypedRateLimitingInterface[string]
	isLeaderFunc               func() bool
	leadershipStateNotif       <-chan struct{}
	webhooks                   []Webhook
}

// NewController returns a new Webhook Controller using admissionregistration/v1.
func NewController(client kubernetes.Interface, secretInformer coreinformers.SecretInformer, validatingWebhookInformer admissioninformers.ValidatingWebhookConfigurationInformer, mutatingWebhookInformer admissioninformers.MutatingWebhookConfigurationInformer, isLeaderFunc func() bool, leadershipStateNotif <-chan struct{}, config Config, wmeta workloadmeta.Component, pp workload.PodPatcher, sh clusterspot.PodHandler, datadogConfig config.Component, rcClient *rcclient.Client, demultiplexer demultiplexer.Component, filterStore workloadfilter.Component, handlers []instrumentation.Handler, informerFactory dynamicinformer.DynamicSharedInformerFactory, csiDriverWatcher libraryinjection.CSIDriverWatcher, ddiTargets autoinstrumentation.DDITargetProvider) *Controller {
	controller := &Controller{
		clientSet:                  client,
		config:                     config,
		secretsLister:              secretInformer.Lister(),
		secretsSynced:              secretInformer.Informer().HasSynced,
		validatingWebhooksInformer: validatingWebhookInformer.Informer(),
		validatingWebhooksLister:   validatingWebhookInformer.Lister(),
		validatingWebhooksSynced:   validatingWebhookInformer.Informer().HasSynced,
		mutatingWebhooksLister:     mutatingWebhookInformer.Lister(),
		mutatingWebhooksSynced:     mutatingWebhookInformer.Informer().HasSynced,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "webhooks"},
		),
		isLeaderFunc:         isLeaderFunc,
		leadershipStateNotif: leadershipStateNotif,
	}
	controller.webhooks = controller.generateWebhooks(datadogConfig, wmeta, rcClient, demultiplexer, pp, sh, filterStore, handlers, informerFactory, csiDriverWatcher, ddiTargets)
	controller.generateTemplates()

	if _, err := secretInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.handleSecret,
		UpdateFunc: controller.handleSecretUpdate,
		DeleteFunc: controller.handleSecret,
	}); err != nil {
		log.Errorf("cannot add event handler to secret informer: %v", err)
	}

	if _, err := validatingWebhookInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.handleWebhook,
		UpdateFunc: controller.handleWebhookUpdate,
		DeleteFunc: controller.handleWebhook,
	}); err != nil {
		log.Errorf("cannot add event handler to validating webhook informer: %v", err)
	}

	if _, err := mutatingWebhookInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.handleWebhook,
		UpdateFunc: controller.handleWebhookUpdate,
		DeleteFunc: controller.handleWebhook,
	}); err != nil {
		log.Errorf("cannot add event handler to mutating webhook informer: %v", err)
	}

	return controller
}

// EnabledWebhooks returns the list of enabled webhooks.
func (c *Controller) EnabledWebhooks() []Webhook {
	var res []Webhook

	for _, webhook := range c.webhooks {
		if webhook.IsEnabled() {
			res = append(res, webhook)
		}
	}

	return res
}

// Run starts the controller to process Secret and Webhook
// events after sync'ing the informer's cache.
func (c *Controller) Run(stopCh <-chan struct{}) {
	defer c.queue.ShutDown()

	log.Infof("Starting webhook controller for secret %s/%s and webhook %s - Using admissionregistration/v1", c.config.getSecretNs(), c.config.getSecretName(), c.config.getWebhookName())
	defer log.Infof("Stopping webhook controller for secret %s/%s and webhook %s", c.config.getSecretNs(), c.config.getSecretName(), c.config.getWebhookName())

	// Check if ValidatingWebhookConfiguration RBACs are enabled.
	err := apiserver.SyncInformers(map[apiserver.InformerName]cache.SharedInformer{apiserver.ValidatingWebhooksInformer: c.validatingWebhooksInformer}, 0)
	if err != nil {
		log.Warnf("Validating Webhook Informer not synced: disabling validation webhook controller")
		c.config.validationEnabled = false
	}

	syncedInformer := []cache.InformerSynced{
		c.secretsSynced,
	}
	if c.config.validationEnabled {
		syncedInformer = append(syncedInformer, c.validatingWebhooksSynced)
	}
	if c.config.mutationEnabled {
		syncedInformer = append(syncedInformer, c.mutatingWebhooksSynced)
	}

	if ok := cache.WaitForCacheSync(stopCh, syncedInformer...); !ok {
		return
	}

	go c.enqueueOnLeaderNotif(stopCh)
	go wait.Until(c.run, time.Second, stopCh)

	// Trigger a reconciliation to create the Webhook if it doesn't exist
	c.triggerReconciliation()

	<-stopCh
}

// run waits for items to process in the work queue.
func (c *Controller) run() {
	for c.processNextWorkItem() {
	}
}

// enqueueOnLeaderNotif watches leader notifications and triggers a
// reconciliation in case the current process becomes leader.
// This ensures that the latest configuration of the leader
// is applied to the webhook object. Typically, during a rolling update.
func (c *Controller) enqueueOnLeaderNotif(stop <-chan struct{}) {
	for {
		select {
		case <-c.leadershipStateNotif:
			if c.isLeaderFunc() {
				log.Infof("Got a leader notification, enqueuing a reconciliation for %q", c.config.getWebhookName())
				c.triggerReconciliation()
			}
		case <-stop:
			return
		}
	}
}

// triggerReconciliation forces a reconciliation loop by enqueuing the webhook object name.
func (c *Controller) triggerReconciliation() {
	c.queue.Add(c.config.getWebhookName())
}

func (c *Controller) getProbeNamespaceSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      common.NamespaceLabelKey,
				Operator: metav1.LabelSelectorOpIn,
				Values:   []string{c.config.getServiceNs()},
			},
		},
	}
}

func (c *Controller) getSecret() (*corev1.Secret, error) {
	secret, err := c.secretsLister.Secrets(c.config.getSecretNs()).Get(c.config.getSecretName())
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, fmt.Errorf("secret %s/%s was not found, aborting the reconciliation", c.config.getSecretNs(), c.config.getSecretName())
		}
	}

	return secret, err
}

// handleSecret enqueues the targeted Secret object when an event occurs.
// It can be a callback function for deletion and addition events.
func (c *Controller) handleSecret(obj interface{}) {
	if !c.isLeaderFunc() {
		return
	}
	if object, ok := obj.(metav1.Object); ok {
		if object.GetNamespace() == c.config.getSecretNs() && object.GetName() == c.config.getSecretName() {
			c.enqueue(object)
		}
	}
}

// handleSecretUpdate handles the new Secret reported in update events.
// It can be a callback function for update events.
func (c *Controller) handleSecretUpdate(oldObj, newObj interface{}) {
	if !c.isLeaderFunc() {
		return
	}

	newSecret, ok := newObj.(*corev1.Secret)
	if !ok {
		log.Debugf("Expected Secret object, got: %v", newObj)
		return
	}

	oldSecret, ok := oldObj.(*corev1.Secret)
	if !ok {
		log.Debugf("Expected Secret object, got: %v", oldObj)
		return
	}

	if newSecret.ResourceVersion == oldSecret.ResourceVersion {
		return
	}

	c.handleSecret(newObj)
}

// handleWebhook enqueues the targeted Webhook object when an event occurs.
// It can be a callback function for deletion and addition events.
func (c *Controller) handleWebhook(obj interface{}) {
	if !c.isLeaderFunc() {
		return
	}
	if object, ok := obj.(metav1.Object); ok {
		if object.GetName() == c.config.getWebhookName() {
			c.enqueue(object)
		}
	}
}

// handleWebhookUpdate handles the new Webhook reported in update events.
// It can be a callback function for update events.
func (c *Controller) handleWebhookUpdate(oldObj, newObj interface{}) {
	if !c.isLeaderFunc() {
		return
	}

	switch newObj.(type) {
	case *admiv1.ValidatingWebhookConfiguration:
		newWebhook, _ := newObj.(*admiv1.ValidatingWebhookConfiguration)
		oldWebhook, ok := oldObj.(*admiv1.ValidatingWebhookConfiguration)
		if !ok {
			log.Debugf("Expected ValidatingWebhookConfiguration object, got: %v", oldObj)
			return
		}

		if newWebhook.ResourceVersion == oldWebhook.ResourceVersion {
			return
		}
		c.handleWebhook(newObj)
	case *admiv1.MutatingWebhookConfiguration:
		newWebhook, _ := newObj.(*admiv1.MutatingWebhookConfiguration)
		oldWebhook, ok := oldObj.(*admiv1.MutatingWebhookConfiguration)
		if !ok {
			log.Debugf("Expected MutatingWebhookConfiguration object, got: %v", oldObj)
			return
		}

		if newWebhook.ResourceVersion == oldWebhook.ResourceVersion {
			return
		}
		c.handleWebhook(newObj)
	default:
		log.Debugf("Expected ValidatingWebhookConfiguration or MutatingWebhookConfiguration object, got: %v", newObj)
		return
	}
}

// enqueue adds a given object to the work queue.
func (c *Controller) enqueue(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		log.Debugf("Couldn't get key for object %v: %v, adding it to the queue with an unnamed key", obj, err)
		c.queue.Add("")
		return
	}
	log.Debugf("Adding object with key %s to the queue", key)
	c.queue.Add(key)
}

// requeue adds an object's key to the work queue for
// a retry if the rate limiter allows it.
func (c *Controller) requeue(key string) {
	c.queue.AddRateLimited(key)
}

// processNextWorkItem handle the reconciliation
// of the Webhook when new item is added to the work queue.
// Always returns true unless the work queue was shutdown.
func (c *Controller) processNextWorkItem() bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)

	if err := c.reconcile(); err != nil {
		c.requeue(key)
		log.Errorf("Couldn't reconcile webhook %s: %v", c.config.getWebhookName(), err)
		metrics.ReconcileErrors.Inc(metrics.WebhooksControllerName)
		return true
	}

	c.queue.Forget(key)
	log.Debugf("Webhook %s reconciled successfully", c.config.getWebhookName())
	metrics.ReconcileSuccess.Inc(metrics.WebhooksControllerName)

	return true
}

// reconcile creates/updates the webhook object on new events.
func (c *Controller) reconcile() error {
	secret, err := c.getSecret()
	if err != nil {
		return err
	}

	if c.config.mutationEnabled {
		mutatingWebhook, err := c.mutatingWebhooksLister.Get(c.config.getWebhookName())
		if err != nil {
			if errors.IsNotFound(err) {
				log.Infof("Mutating Webhook %s was not found, creating it", c.config.getWebhookName())
				err := c.createMutatingWebhook(secret)
				if err != nil {
					log.Errorf("Failed to create Mutating Webhook %s: %v", c.config.getWebhookName(), err)
				}
			}
		} else {
			log.Debugf("Mutating Webhook %s was found, updating it", c.config.getWebhookName())
			err := c.updateMutatingWebhook(secret, mutatingWebhook)
			if err != nil {
				log.Errorf("Failed to update Mutating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		}
	} else {
		mutatingWebhook, err := c.mutatingWebhooksLister.Get(c.config.getWebhookName())
		if err != nil {
			if !errors.IsNotFound(err) {
				log.Errorf("Failed to get Mutating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		} else {
			log.Infof("Mutating Webhook %s was found, deleting it", c.config.getWebhookName())
			err := c.deleteMutatingWebhook(mutatingWebhook)
			if err != nil {
				log.Errorf("Failed to delete Mutating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		}
	}

	if c.config.validationEnabled {
		validatingWebhook, err := c.validatingWebhooksLister.Get(c.config.getWebhookName())
		if err != nil {
			if errors.IsNotFound(err) {
				log.Infof("Validating Webhook %s was not found, creating it", c.config.getWebhookName())
				err := c.createValidatingWebhook(secret)
				if err != nil {
					log.Errorf("Failed to create Validating Webhook %s: %v", c.config.getWebhookName(), err)
				}
			}
		} else {
			log.Debugf("Validating Webhook %s was found, updating it", c.config.getWebhookName())
			err := c.updateValidatingWebhook(secret, validatingWebhook)
			if err != nil {
				log.Errorf("Failed to update Validating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		}
	} else {
		validatingWebhook, err := c.validatingWebhooksLister.Get(c.config.getWebhookName())
		if err != nil {
			if !errors.IsNotFound(err) {
				log.Errorf("Failed to get Validating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		} else {
			log.Infof("Validating Webhook %s was found, deleting it", c.config.getWebhookName())
			err := c.deleteValidatingWebhook(validatingWebhook)
			if err != nil {
				log.Errorf("Failed to delete Validating Webhook %s: %v", c.config.getWebhookName(), err)
			}
		}
	}

	return err
}

// createValidatingWebhook creates a new ValidatingWebhookConfiguration object.
func (c *Controller) createValidatingWebhook(secret *corev1.Secret) error {
	webhook := &admiv1.ValidatingWebhookConfiguration{
		Name:     c.config.getWebhookName(),
		Webhooks: c.newValidatingWebhooks(secret),
	}

	_, err := c.clientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(context.TODO(), webhook, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		log.Infof("Validating Webhook %s already exists", webhook.GetName())
		return nil
	}

	return err
}

// updateValidatingWebhook stores a new configuration in the ValidatingWebhookConfiguration object.
func (c *Controller) updateValidatingWebhook(secret *corev1.Secret, webhook *admiv1.ValidatingWebhookConfiguration) error {
	webhook = webhook.DeepCopy()
	webhook.Webhooks = c.newValidatingWebhooks(secret)
	_, err := c.clientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(context.TODO(), webhook, metav1.UpdateOptions{})
	return err
}

// newValidatingWebhooks generates Webhook objects from config templates with updated CABundle from Secret.
func (c *Controller) newValidatingWebhooks(secret *corev1.Secret) []admiv1.ValidatingWebhook {
	webhooks := []admiv1.ValidatingWebhook{}
	for _, tpl := range c.validatingWebhookTemplates {
		tpl.ClientConfig.CABundle = certificate.GetCABundle(secret.Data)
		webhooks = append(webhooks, tpl)
	}

	return webhooks
}

// deleteValidatingWebhook deletes the ValidatingWebhookConfiguration object.
func (c *Controller) deleteValidatingWebhook(webhook *admiv1.ValidatingWebhookConfiguration) error {
	err := c.clientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(context.TODO(), webhook.Name, metav1.DeleteOptions{})
	return err
}

// createMutatingWebhook creates a new MutatingWebhookConfiguration object.
func (c *Controller) createMutatingWebhook(secret *corev1.Secret) error {
	webhook := &admiv1.MutatingWebhookConfiguration{
		Name:     c.config.getWebhookName(),
		Webhooks: c.newMutatingWebhooks(secret),
	}

	_, err := c.clientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(context.TODO(), webhook, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		log.Infof("Mutating Webhook %s already exists", webhook.GetName())
		return nil
	}

	return err
}

// updateMutatingWebhook stores a new configuration in the MutatingWebhookConfiguration object.
func (c *Controller) updateMutatingWebhook(secret *corev1.Secret, webhook *admiv1.MutatingWebhookConfiguration) error {
	webhook = webhook.DeepCopy()
	webhook.Webhooks = c.newMutatingWebhooks(secret)
	_, err := c.clientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Update(context.TODO(), webhook, metav1.UpdateOptions{})
	return err
}

// newMutatingWebhooks generates Webhook objects from config templates with updated CABundle from Secret.
func (c *Controller) newMutatingWebhooks(secret *corev1.Secret) []admiv1.MutatingWebhook {
	webhooks := []admiv1.MutatingWebhook{}
	for _, tpl := range c.mutatingWebhookTemplates {
		tpl.ClientConfig.CABundle = certificate.GetCABundle(secret.Data)
		webhooks = append(webhooks, tpl)
	}

	return webhooks
}

// deleteMutatingWebhook deletes the MutatingWebhookConfiguration object.
func (c *Controller) deleteMutatingWebhook(webhook *admiv1.MutatingWebhookConfiguration) error {
	err := c.clientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(context.TODO(), webhook.Name, metav1.DeleteOptions{})
	return err
}

// generateTemplates generates the webhook templates from the configuration.
func (c *Controller) generateTemplates() {
	// Generate validating webhook templates
	validatingWebhooks := []admiv1.ValidatingWebhook{}
	for _, webhook := range c.webhooks {
		if !webhook.IsEnabled() || webhook.WebhookType() != common.ValidatingWebhook {
			continue
		}
		nsSelector, objSelector := webhook.LabelSelectors(c.config.useNamespaceSelector())
		validatingWebhooks = append(
			validatingWebhooks,
			c.getValidatingWebhookSkeleton(
				webhook.Name(),
				webhook.Endpoint(),
				webhook.Operations(),
				webhook.Resources(),
				nsSelector,
				objSelector,
				webhook.MatchConditions(),
				webhook.Timeout(),
			),
		)
	}
	c.validatingWebhookTemplates = validatingWebhooks

	// Generate mutating webhook templates
	mutatingWebhooks := []admiv1.MutatingWebhook{}
	for _, webhook := range c.webhooks {
		if !webhook.IsEnabled() || webhook.WebhookType() != common.MutatingWebhook {
			continue
		}
		nsSelector, objSelector := webhook.LabelSelectors(c.config.useNamespaceSelector())
		mutatingWebhooks = append(
			mutatingWebhooks,
			c.getMutatingWebhookSkeleton(
				webhook.Name(),
				webhook.Endpoint(),
				webhook.Operations(),
				webhook.Resources(),
				nsSelector,
				objSelector,
				webhook.MatchConditions(),
				webhook.Timeout(),
			),
		)
	}

	if c.config.probeEnabled && len(mutatingWebhooks) > 0 {
		probeEndpoint := *mutatingWebhooks[0].ClientConfig.Service.Path
		mutatingWebhooks = append(mutatingWebhooks, c.getMutatingWebhookSkeleton(
			"probe",
			probeEndpoint,
			[]admiv1.OperationType{admiv1.Create},
			[]common.WebhookResourceRule{{APIGroup: "", APIVersion: "v1", Resources: []string{"configmaps"}}},
			c.getProbeNamespaceSelector(),
			&metav1.LabelSelector{
				MatchLabels: map[string]string{
					common.ProbeLabelKey: "true",
				},
			},
			nil,
			0,
		))
	}

	c.mutatingWebhookTemplates = mutatingWebhooks
}

func (c *Controller) getValidatingWebhookSkeleton(nameSuffix, path string, operations []admiv1.OperationType, resources []common.WebhookResourceRule, namespaceSelector, objectSelector *metav1.LabelSelector, matchConditions []admiv1.MatchCondition, timeout int32) admiv1.ValidatingWebhook {
	namespaceSelector = common.EnsureAKSSelectors(namespaceSelector)
	matchPolicy := admiv1.Exact
	sideEffects := admiv1.SideEffectClassNone
	port := c.config.getServicePort()
	if timeout == 0 {
		timeout = c.config.getTimeout()
	}
	failurePolicy := c.getFailurePolicy()

	webhook := admiv1.ValidatingWebhook{
		Name: c.config.configName(nameSuffix),
		ClientConfig: admiv1.WebhookClientConfig{
			Service: &admiv1.ServiceReference{
				Namespace: c.config.getServiceNs(),
				Name:      c.config.getServiceName(),
				Port:      &port,
				Path:      &path,
			},
		},
		FailurePolicy:           &failurePolicy,
		MatchPolicy:             &matchPolicy,
		SideEffects:             &sideEffects,
		TimeoutSeconds:          &timeout,
		AdmissionReviewVersions: []string{"v1"},
		NamespaceSelector:       namespaceSelector,
		ObjectSelector:          objectSelector,
		MatchConditions:         matchConditions,
	}

	for _, rule := range resources {
		webhook.Rules = append(webhook.Rules, admiv1.RuleWithOperations{
			Operations:  operations,
			APIGroups:   []string{rule.APIGroup},
			APIVersions: []string{rule.APIVersion},
			Resources:   rule.Resources,
		})
	}

	return webhook
}

func (c *Controller) getMutatingWebhookSkeleton(nameSuffix, path string, operations []admiv1.OperationType, resources []common.WebhookResourceRule, namespaceSelector, objectSelector *metav1.LabelSelector, matchConditions []admiv1.MatchCondition, timeout int32) admiv1.MutatingWebhook {
	namespaceSelector = common.EnsureAKSSelectors(namespaceSelector)
	matchPolicy := admiv1.Exact
	sideEffects := admiv1.SideEffectClassNone
	port := c.config.getServicePort()
	if timeout == 0 {
		timeout = c.config.getTimeout()
	}
	failurePolicy := c.getFailurePolicy()
	reinvocationPolicy := c.getReinvocationPolicy()

	webhook := admiv1.MutatingWebhook{
		Name: c.config.configName(nameSuffix),
		ClientConfig: admiv1.WebhookClientConfig{
			Service: &admiv1.ServiceReference{
				Namespace: c.config.getServiceNs(),
				Name:      c.config.getServiceName(),
				Port:      &port,
				Path:      &path,
			},
		},
		ReinvocationPolicy:      &reinvocationPolicy,
		FailurePolicy:           &failurePolicy,
		MatchPolicy:             &matchPolicy,
		SideEffects:             &sideEffects,
		TimeoutSeconds:          &timeout,
		AdmissionReviewVersions: []string{"v1"},
		NamespaceSelector:       namespaceSelector,
		ObjectSelector:          objectSelector,
		MatchConditions:         matchConditions,
	}

	for _, rule := range resources {
		webhook.Rules = append(webhook.Rules, admiv1.RuleWithOperations{
			Operations:  operations,
			APIGroups:   []string{rule.APIGroup},
			APIVersions: []string{rule.APIVersion},
			Resources:   rule.Resources,
		})
	}

	return webhook
}

func (c *Controller) getFailurePolicy() admiv1.FailurePolicyType {
	policy := strings.ToLower(c.config.getFailurePolicy())
	switch policy {
	case "ignore":
		return admiv1.Ignore
	case "fail":
		return admiv1.Fail
	default:
		log.Warnf("Unknown failure policy %s - defaulting to 'Ignore'", policy)
		return admiv1.Ignore
	}
}

func (c *Controller) getReinvocationPolicy() admiv1.ReinvocationPolicyType {
	policy := strings.ToLower(c.config.getReinvocationPolicy())
	switch policy {
	case "ifneeded":
		return admiv1.IfNeededReinvocationPolicy
	case "never":
		return admiv1.NeverReinvocationPolicy
	default:
		log.Warnf("Unknown reinvocation policy %q - defaulting to %q", c.config.getReinvocationPolicy(), admiv1.IfNeededReinvocationPolicy)
		return admiv1.IfNeededReinvocationPolicy
	}
}
