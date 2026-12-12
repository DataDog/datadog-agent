// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eksidentity resolves authoritative EKS cluster identity from the Cluster Agent.
package eksidentity

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/cache"
	ec2tags "github.com/DataDog/datadog-agent/pkg/util/ec2/tags"
	"github.com/DataDog/datadog-agent/pkg/util/eks"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/cloudprovider"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"golang.org/x/sync/singleflight"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// clusterNameRetryTTL bounds how often cluster name discovery is retried when the
// EC2 kubernetes.io/cluster/<name> tag was not available. Both a missing name and a
// configured-name fallback are cached with this TTL so a transient EC2 tag failure at
// startup cannot pin the wrong name for the lifetime of the Cluster Agent.
const clusterNameRetryTTL = 5 * time.Minute

// clusterNameDiscoveryTimeout bounds the EC2 tag lookup (IMDS, then the EC2 API) inside the
// resolve budget. The lookup also ends early enough to leave DescribeCluster at least
// describeClusterReserve of the budget.
const clusterNameDiscoveryTimeout = 1 * time.Second

// describeClusterReserve is the part of the resolve budget the EC2 tag lookup leaves to
// DescribeCluster.
const describeClusterReserve = 1500 * time.Millisecond

// clusterNameTimeoutTTL is how long a timed out EC2 tag lookup is remembered.
const clusterNameTimeoutTTL = 5 * time.Second

// resolveBudget bounds one whole resolve: the distribution check, the EC2 tag lookup and
// DescribeCluster. It is below the node Agent client's 3s ResponseHeaderTimeout, so a cold
// resolve answers the request that started it.
const resolveBudget = 2500 * time.Millisecond

// serviceAccountCAPath is where Kubernetes mounts the cluster CA into every pod, including
// Fargate pods. It is the path rest.InClusterConfig reads.
const serviceAccountCAPath = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

// ErrNotEKS indicates the Cluster Agent is not running on an EKS cluster.
var ErrNotEKS = errors.New("cluster is not EKS")

// ErrClusterNameUnavailable indicates that no EKS cluster name could be determined.
var ErrClusterNameUnavailable = errors.New("EKS cluster name is unavailable")

// ErrClusterUnverified indicates that the only cluster name available is the configured one and
// the cluster CA needed to check it against EKS could not be read.
var ErrClusterUnverified = errors.New("configured EKS cluster name cannot be verified without the cluster CA")

// ErrNotDetermined indicates that the identity is not known yet and a later attempt can find it:
// the distribution could not be determined (the API server is not reachable yet), the EC2 tag
// lookup ran out of time, or the resolve ran out of its budget. Each is remembered for a few
// seconds at most.
var ErrNotDetermined = errors.New("EKS cluster identity is not determined yet")

// Injectable for tests; production values are the real detectors.
var (
	detectDistribution   = cloudprovider.DCAGetDistribution
	ec2ClusterNames      = clusterNamesFromEC2Tags
	ec2Tags              = ec2tags.GetTags
	configuredCluster    = clustername.GetClusterName
	resolveIdentityByKey = eks.GetClusterIdentity
	readClusterCA        = func() ([]byte, error) { return os.ReadFile(serviceAccountCAPath) }
)

// discoveredName is a cluster name and whether it came from the node's EC2 tags.
type discoveredName struct {
	name    string
	fromEC2 bool
	// others are the node's other kubernetes.io/cluster/<name> tag names, in order. They are
	// tried, with the CA check, when name fails it.
	others []string
	// timedOut is set when the EC2 tag lookup ran out of time, so the tags may hold the name.
	timedOut bool
	// recheck is set when an EC2 tag name failed the CA check and is only kept until the next
	// lookup.
	recheck bool
}

// Resolve resolves authoritative EKS identity from the Cluster Agent.
// The EC2 kubernetes.io/cluster/<name> tag preserves the real EKS name; the configured
// Datadog cluster name is only a fallback because customers may choose a different display name.
// The distribution check is served by cloudprovider's permanent cache; the discovered name
// (or its absence) is cached here so node requests do not re-run EC2 tag discovery.
//
// DescribeCluster is trusted only for the cluster this pod runs in: its certificate authority
// must be the CA mounted into this pod. A name can be stale or reused (a blue/green pair, a
// recreated cluster, a copied values file), and the ARN of such a cluster passes every other
// check. When the CA cannot be read, only the EC2 tag name, which EKS sets on this cluster's
// nodes, is used.
func Resolve(ctx context.Context) (*eks.ClusterIdentity, error) {
	// Every node Agent asks at once after a Cluster Agent restart. They share one resolve, so
	// they make one EC2 tag lookup and one DescribeCluster instead of one each. The resolve runs
	// detached from the node request that started it, so that node disconnecting does not fail
	// it for the others, and within resolveBudget, so it answers before the node gives up.
	results := resolveGroup.DoChan("resolve", func() (v interface{}, err error) {
		defer func() {
			// DoChan re-panics in a new goroutine, which would crash the Cluster Agent.
			if r := recover(); r != nil {
				log.Errorf("EKS cluster identity resolution panicked: %v", r)
				v, err = nil, fmt.Errorf("EKS cluster identity resolution panicked: %v", r)
			}
		}()
		resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolveBudget)
		defer cancel()
		return resolve(resolveCtx)
	})
	// The resolve's own ctx bounds the steps that honor it. Not all do: HostNodeName connects
	// through GetAPIClient, which takes no ctx. So each caller also stops waiting after
	// resolveBudget, and the resolve goes on in the background for the next request.
	budget := time.NewTimer(resolveBudget)
	defer budget.Stop()
	var res singleflight.Result
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res = <-results:
	case <-budget.C:
		select {
		case res = <-results:
		default:
			return nil, finalAfterStartup(fmt.Errorf("%w: %w", ErrNotDetermined, context.DeadlineExceeded))
		}
	}
	if res.Err != nil {
		return nil, finalAfterStartup(res.Err)
	}
	id := *res.Val.(*eks.ClusterIdentity)
	return &id, nil
}

// resolveGroup coalesces concurrent Resolve calls.
var resolveGroup singleflight.Group

// distributionFailureKey caches why the kube distribution is not known, so a burst of node
// requests makes one API server lookup and logs at most once.
var distributionFailureKey = cache.BuildAgentKey("eks", "distribution-failure")

const (
	// distributionFailureTTL is how long a final self-node failure (RBAC Forbidden, NotFound)
	// is remembered.
	distributionFailureTTL = clusterNameRetryTTL
	// notDeterminedTTL is how long a distribution that is not known yet is remembered.
	notDeterminedTTL = 3 * time.Second
	// notDeterminedPeriod is how long after the Cluster Agent starts a missing answer is
	// reported to nodes as not determined yet. After that it is not a startup state any more.
	notDeterminedPeriod = time.Minute
)

// processStart is when this Cluster Agent started.
var processStart = time.Now()

// clusterAgentUptime is variable for tests.
var clusterAgentUptime = func() time.Duration { return time.Since(processStart) }

// kubeDistribution is the Cluster Agent's kube distribution. When it is not known, the reason is
// remembered: a self node the Cluster Agent may not read (RBAC Forbidden) or that is gone
// (NotFound) does not change within seconds and is final for nodes, anything else is not
// determined yet.
func kubeDistribution(ctx context.Context) (string, error) {
	if cached, found := cache.Cache.Get(distributionFailureKey); found {
		if err, ok := cached.(error); ok {
			return "", err
		}
	}
	distribution, err := detectDistribution(ctx)
	if err == nil {
		return distribution, nil
	}
	if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
		err = fmt.Errorf("kube distribution: %w", err)
		logged := false
		ownNodeWarned.Do(func() {
			logged = true
			log.Warnf("Unable to read the Cluster Agent's own node to check for EKS, retrying every %s: %v", distributionFailureTTL, err)
		})
		if !logged {
			log.Debugf("Unable to read the Cluster Agent's own node to check for EKS, retrying in %s: %v", distributionFailureTTL, err)
		}
		cache.Cache.Set(distributionFailureKey, err, distributionFailureTTL)
		return "", err
	}
	err = fmt.Errorf("kube distribution: %w: %w", ErrNotDetermined, err)
	log.Debugf("EKS cluster identity: %v", err)
	cache.Cache.Set(distributionFailureKey, err, notDeterminedTTL)
	return "", err
}

// finalAfterStartup turns a not determined answer into a final one once the Cluster Agent has
// been up for notDeterminedPeriod: nodes then stop waiting for it, and pick the identity up
// from their host tags when it is found. This includes the resolve's own timeout, although
// pkg/util/eks asks EKS again 2s later: the error is rebuilt without its chain on purpose, so
// the handler does not mark it retry from its cache expiry.
func finalAfterStartup(err error) error {
	if errors.Is(err, ErrNotDetermined) && clusterAgentUptime() > notDeterminedPeriod {
		return errors.New("EKS cluster identity not found since the Cluster Agent started: " + err.Error())
	}
	return err
}

func resolve(ctx context.Context) (*eks.ClusterIdentity, error) {
	distribution, err := kubeDistribution(ctx)
	if err != nil {
		return nil, err
	}
	if distribution != "eks" {
		return nil, ErrNotEKS
	}

	discovered := discoverClusterName(ctx)
	if discovered.name == "" {
		if discovered.timedOut {
			// The EC2 tags may hold the name: not final.
			return nil, fmt.Errorf("EC2 tag lookup timed out: %w", ErrNotDetermined)
		}
		return nil, ErrClusterNameUnavailable
	}
	clusterCA, err := readClusterCA()
	if err == nil && !containsCertificate(clusterCA) {
		// An empty or PEM-less file cannot verify anything. Treat it as unreadable rather than
		// failing every lookup as a mismatch.
		err = errors.New("the cluster CA file holds no certificate")
	}
	if err != nil {
		if !discovered.fromEC2 {
			if discovered.timedOut {
				return nil, fmt.Errorf("EC2 tag lookup timed out: %w", ErrNotDetermined)
			}
			return nil, ErrClusterUnverified
		}
		log.Debugf("Cannot read the cluster CA to verify the EKS cluster, using the EC2 tag cluster name: %v", err)
		clusterCA = nil
	}
	id, err := resolveIdentityByKey(ctx, discovered.name, clusterCA)
	if clusterCA != nil && mayBeStaleName(err) {
		// The name may be stale: a node can carry the tag of an older cluster, and that name
		// can sort first. Try the node's other cluster tags, then the configured name. Each is
		// used only when it passes the CA check, which proves it is this cluster.
		if fallback, ok := resolveOtherNames(ctx, discovered, clusterCA); ok {
			return fallback, nil
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %w", ErrNotDetermined, ctx.Err())
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// The resolve ran out of its own budget. pkg/util/eks remembers that for a couple of
		// seconds only, so a node may ask again within its startup budget.
		return nil, fmt.Errorf("%w: %w", ErrNotDetermined, err)
	}
	if mayBeStaleName(err) && discovered.fromEC2 && !discovered.recheck {
		// The EC2 tag name is otherwise cached for good. Keep it for clusterNameRetryTTL only,
		// and look it up again then, in case the node's tags change. Set once, so that the
		// resolves in between do not push the lookup back.
		discovered.recheck = true
		cache.Cache.Set(cache.BuildAgentKey("eks", "cluster-name"), discovered, clusterNameRetryTTL)
	}
	return id, err
}

// mayBeStaleName reports whether DescribeCluster's answer can mean the name is not this
// cluster's: it names a cluster with another CA, no cluster at all, or a cluster the Cluster
// Agent may not describe (eks:DescribeCluster scoped to this cluster denies any other). Other
// failures (throttling, a timeout, an invalid answer) say nothing about the name.
func mayBeStaleName(err error) bool {
	if errors.Is(err, eks.ErrClusterMismatch) {
		return true
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) {
		return false
	}
	switch coded.ErrorCode() {
	case "ResourceNotFoundException", "AccessDeniedException":
		return true
	}
	return false
}

// resolveOtherNames tries, after the discovered name failed, the node's other EC2 cluster tag
// names and then the configured cluster name, in that order and within ctx. clusterCA must be
// set: a name is used only when DescribeCluster returns this cluster's CA for it. That proves
// the name is this cluster's, so the first name that passes is cached for good, whichever source
// it came from, and the stale name is not asked again.
func resolveOtherNames(ctx context.Context, discovered discoveredName, clusterCA []byte) (*eks.ClusterIdentity, bool) {
	candidates := slices.Clone(discovered.others)
	if discovered.fromEC2 {
		if configured := configuredCluster(ctx, ""); configured != "" && configured != discovered.name && !slices.Contains(candidates, configured) {
			candidates = append(candidates, configured)
		}
	}
	for _, name := range candidates {
		if ctx.Err() != nil {
			return nil, false
		}
		id, err := resolveIdentityByKey(ctx, name, clusterCA)
		if err != nil {
			log.Debugf("EKS cluster name %q is not this cluster either: %v", name, err)
			continue
		}
		fromEC2 := slices.Contains(discovered.others, name)
		log.Infof("EKS cluster name %q is not this cluster's, using %q, which matches the cluster CA", discovered.name, name)
		cache.Cache.Set(cache.BuildAgentKey("eks", "cluster-name"), discoveredName{name: name, fromEC2: fromEC2}, cache.NoExpiration)
		return id, true
	}
	return nil, false
}

// containsCertificate reports whether a PEM bundle holds at least one certificate.
func containsCertificate(bundle []byte) bool {
	for {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			return false
		}
		if block.Type == "CERTIFICATE" {
			return true
		}
	}
}

// clusterNamesFromEC2Tags returns the EKS cluster names from the node's
// kubernetes.io/cluster/<name> EC2 tags, sorted and without duplicates. A node can carry several
// (a migrated node group, a tag copied from another cluster) and their order is not stable, so
// they are sorted to try them in the same order every time. The shared ec2tags.GetClusterName
// keeps its first-tag behavior, which other callers (kube_cluster_name) depend on.
func clusterNamesFromEC2Tags(ctx context.Context) ([]string, error) {
	tags, err := ec2Tags(ctx)
	if err != nil {
		return nil, err
	}
	const prefix = "kubernetes.io/cluster/"
	var names []string
	for _, tag := range tags {
		key, _, _ := strings.Cut(tag, ":")
		candidate, ok := strings.CutPrefix(key, prefix)
		if !ok || candidate == "" {
			continue
		}
		names = append(names, candidate)
	}
	if len(names) == 0 {
		return nil, errors.New("no kubernetes.io/cluster tag in the EC2 tags")
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func discoverClusterName(ctx context.Context) discoveredName {
	cacheKey := cache.BuildAgentKey("eks", "cluster-name")
	if cached, found := cache.Cache.Get(cacheKey); found {
		if name, ok := cached.(discoveredName); ok {
			return name
		}
	}

	// The EC2 tag carries the real EKS cluster name (which may contain upper-case
	// characters the Datadog cluster name cannot). Only that source is cached permanently.
	// The lookup goes through IMDS, which from a pod does not work on nodes whose IMDS hop
	// limit is 1 (AL2023 managed node groups by default answer 401). The name then comes from
	// cluster_name, which is used only when it verifies against the pod's cluster CA.
	// ctx is the shared resolve's own context (see Resolve), so a node disconnecting does not
	// cut the lookup short.
	lookupTimeout := clusterNameDiscoveryTimeout
	if deadline, ok := ctx.Deadline(); ok {
		lookupTimeout = min(lookupTimeout, time.Until(deadline)-describeClusterReserve)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	clusterNames, err := ec2ClusterNames(lookupCtx)
	timedOut := lookupCtx.Err() != nil
	cancel()
	if err == nil && len(clusterNames) > 0 && clusterNames[0] != "" {
		discovered := discoveredName{name: clusterNames[0], fromEC2: true, others: clusterNames[1:]}
		cache.Cache.Set(cacheKey, discovered, cache.NoExpiration)
		return discovered
	}

	// Fallback to the configured Datadog cluster name. It may differ from the real EKS
	// name, so it is only cached briefly and EC2 tag discovery is retried afterwards. A lookup
	// that ran out of time says nothing about the EC2 tags, so it is cached for a few seconds
	// only, enough to keep a burst of node requests from repeating it.
	discovered := discoveredName{name: configuredCluster(ctx, "")}
	if timedOut {
		log.Debugf("EKS cluster name lookup from EC2 tags timed out, retrying in %s: %v", clusterNameTimeoutTTL, err)
		discovered.timedOut = true
		cache.Cache.Set(cacheKey, discovered, clusterNameTimeoutTTL)
		return discovered
	}
	log.Debugf("EKS cluster name is not available from EC2 tags (retry in %s), falling back to the configured cluster name: %v", clusterNameRetryTTL, err)
	cache.Cache.Set(cacheKey, discovered, clusterNameRetryTTL)
	return discovered
}

// Tags returns the identity as low-cardinality tags, or nil when unavailable.
func Tags(ctx context.Context) []string {
	identity, err := Resolve(ctx)
	if err != nil {
		log.Debugf("EKS cluster identity is not available for the Cluster Agent's own tags: %v", err)
		return nil
	}
	return identity.Tags()
}

// ownNodeWarned makes the resolver log a self node it may not read at Warn once per process.
var ownNodeWarned sync.Once
