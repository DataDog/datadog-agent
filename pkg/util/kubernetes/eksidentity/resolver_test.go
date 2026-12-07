// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eksidentity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/eks"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type stubState struct {
	requested   string
	requestedCA []byte
	ec2Lookups  int
	resolveCall int
}

var testClusterCA = []byte("-----BEGIN CERTIFICATE-----\nY2x1c3Rlcg==\n-----END CERTIFICATE-----\n")

func stub(t *testing.T, distribution string, ec2Name string, ec2Err error, configured string) *stubState {
	t.Helper()
	cache.Cache.Delete(cache.BuildAgentKey("eks", "cluster-name"))
	cache.Cache.Delete(distributionFailureKey)
	origDistribution, origEC2, origConfigured, origResolve, origCA := detectDistribution, ec2ClusterNames, configuredCluster, resolveIdentityByKey, readClusterCA
	origUptime := clusterAgentUptime
	t.Cleanup(func() {
		detectDistribution, ec2ClusterNames, configuredCluster, resolveIdentityByKey, readClusterCA = origDistribution, origEC2, origConfigured, origResolve, origCA
		clusterAgentUptime = origUptime
		cache.Cache.Delete(cache.BuildAgentKey("eks", "cluster-name"))
		cache.Cache.Delete(distributionFailureKey)
	})
	clusterAgentUptime = func() time.Duration { return 0 }

	state := &stubState{}
	detectDistribution = func(context.Context) (string, error) { return distribution, nil }
	ec2ClusterNames = func(context.Context) ([]string, error) {
		state.ec2Lookups++
		if ec2Name == "" {
			return nil, ec2Err
		}
		return []string{ec2Name}, ec2Err
	}
	configuredCluster = func(context.Context, string) string { return configured }
	readClusterCA = func() ([]byte, error) { return testClusterCA, nil }
	resolveIdentityByKey = func(_ context.Context, name string, clusterCA []byte) (*eks.ClusterIdentity, error) {
		state.requested = name
		state.requestedCA = clusterCA
		state.resolveCall++
		return &eks.ClusterIdentity{
			ClusterName: name,
			ClusterARN:  "arn:aws:eks:us-west-2:123456789012:cluster/" + name,
			AccountID:   "123456789012",
			Region:      "us-west-2",
		}, nil
	}
	return state
}

func TestResolveRefusesNonEKS(t *testing.T) {
	state := stub(t, "gke", "orders", nil, "orders")
	identity, err := Resolve(t.Context())
	assert.Nil(t, identity)
	assert.ErrorIs(t, err, ErrNotEKS)
	assert.Empty(t, state.requested)
	assert.Equal(t, 0, state.ec2Lookups, "non-EKS clusters must not run cluster name discovery")
	assert.Nil(t, Tags(t.Context()))
}

func TestResolvePrefersEC2ClusterTag(t *testing.T) {
	state := stub(t, "eks", "Orders_Prod", nil, "orders-prod")
	identity, err := Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Orders_Prod", state.requested)
	assert.Equal(t, "arn:aws:eks:us-west-2:123456789012:cluster/Orders_Prod", identity.ClusterARN)
}

func TestResolveFallsBackToConfiguredName(t *testing.T) {
	state := stub(t, "eks", "", errors.New("no ec2 tags"), "orders")
	_, err := Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "orders", state.requested)
	assert.ElementsMatch(t, []string{
		"eks_cluster_arn:arn:aws:eks:us-west-2:123456789012:cluster/orders",
		"eks_cluster_account:123456789012",
		"eks_cluster_region:us-west-2",
	}, Tags(t.Context()))
}

func TestResolveFailsWithoutClusterName(t *testing.T) {
	state := stub(t, "eks", "", nil, "")
	identity, err := Resolve(t.Context())
	assert.Nil(t, identity)
	assert.ErrorIs(t, err, ErrClusterNameUnavailable)
	assert.Empty(t, state.requested)

	// The absence is cached so repeated node requests do not re-run discovery.
	_, err = Resolve(t.Context())
	assert.ErrorIs(t, err, ErrClusterNameUnavailable)
	assert.Equal(t, 1, state.ec2Lookups)
}

func TestResolveCachesDiscoveredClusterName(t *testing.T) {
	state := stub(t, "eks", "orders", nil, "")
	for range 3 {
		_, err := Resolve(t.Context())
		require.NoError(t, err)
	}
	assert.Equal(t, 1, state.ec2Lookups, "cluster name must be discovered once")
	assert.Equal(t, 3, state.resolveCall, "identity resolution itself is cached by pkg/util/eks")
}

func TestResolveRetriesEC2TagAfterConfiguredFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ec2Err := errors.New("ec2 tags unavailable")
		state := stub(t, "eks", "", ec2Err, "orders-display-name")
		_, err := Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "orders-display-name", state.requested, "configured name is the fallback")

		// Once the EC2 tag becomes available, the fallback must not pin the display name.
		ec2ClusterNames = func(context.Context) ([]string, error) { state.ec2Lookups++; return []string{"OrdersProd"}, nil }
		_, err = Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "orders-display-name", state.requested, "fallback is served from cache until the retry TTL")
		assert.Equal(t, 1, state.ec2Lookups)

		time.Sleep(clusterNameRetryTTL + time.Second)
		_, err = Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "OrdersProd", state.requested, "EC2 tag name must replace the configured fallback")
		assert.Equal(t, 2, state.ec2Lookups, "EC2 tag discovery must be retried after the fallback TTL")

		// The EC2 derived name is cached permanently.
		time.Sleep(clusterNameRetryTTL + time.Second)
		_, err = Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, state.ec2Lookups)
	})
}

func TestResolveDoesNotPinFallbackWhenCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := stub(t, "eks", "", nil, "orders-display-name")
		// The EC2 tag lookup only answers when its ctx is done, like a slow IMDS call.
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			state.ec2Lookups++
			<-ctx.Done()
			return nil, ctx.Err()
		}

		// The node that triggered discovery disconnects right away. The shared resolve goes on
		// and its lookup times out.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := Resolve(ctx)
		require.ErrorIs(t, err, context.Canceled)
		// A second node joins the same shared resolve and waits for it.
		_, _ = Resolve(t.Context())
		assert.Equal(t, 1, state.ec2Lookups, "the second node shared the first lookup")

		// EC2 tags are now reachable. A cancelled or timed out lookup must not have cached the
		// configured name for clusterNameRetryTTL, only for the short timeout TTL.
		ec2ClusterNames = func(context.Context) ([]string, error) { state.ec2Lookups++; return []string{"OrdersProd"}, nil }
		time.Sleep(clusterNameTimeoutTTL + time.Second)
		_, err = Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "OrdersProd", state.requested)
	})
}

func TestResolveBoundsEC2TagDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub(t, "eks", "", nil, "orders")
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		_, err := Resolve(t.Context())
		require.NoError(t, err, "the configured name is used for this request")
		assert.LessOrEqual(t, time.Since(start), clusterNameDiscoveryTimeout, "discovery has its own short budget")
	})
}

func TestResolveVerifiesAgainstTheClusterCA(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ec2Name  string
		ec2Err   error
		wantName string
	}{
		{name: "EC2 tag name", ec2Name: "Orders_Prod", wantName: "Orders_Prod"},
		{name: "configured fallback", ec2Err: errors.New("no ec2 tags"), wantName: "orders"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stub(t, "eks", tc.ec2Name, tc.ec2Err, "orders")
			_, err := Resolve(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.wantName, state.requested)
			assert.Equal(t, testClusterCA, state.requestedCA, "the pod's cluster CA is passed for verification")
		})
	}
}

func TestResolveRefusesUnverifiedConfiguredName(t *testing.T) {
	// Without the cluster CA, a configured name can name another cluster (a stale value, a
	// blue/green pair), so it is not used.
	state := stub(t, "eks", "", errors.New("no ec2 tags"), "orders")
	readClusterCA = func() ([]byte, error) { return nil, os.ErrNotExist }
	identity, err := Resolve(t.Context())
	assert.Nil(t, identity)
	assert.ErrorIs(t, err, ErrClusterUnverified)
	assert.Equal(t, 0, state.resolveCall)
}

func TestResolveUsesEC2NameWithoutClusterCA(t *testing.T) {
	// The EC2 kubernetes.io/cluster/<name> tag is set by EKS on the node this pod runs on, so it
	// names this cluster even when the CA cannot be read.
	state := stub(t, "eks", "Orders_Prod", nil, "orders")
	readClusterCA = func() ([]byte, error) { return nil, os.ErrNotExist }
	_, err := Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Orders_Prod", state.requested)
	assert.Nil(t, state.requestedCA)
}

func TestResolveTimedOutLookupWithoutCAIsNotDeterminedYet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := stub(t, "eks", "", nil, "orders")
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			state.ec2Lookups++
			<-ctx.Done()
			return nil, ctx.Err()
		}
		readClusterCA = func() ([]byte, error) { return nil, os.ErrNotExist }

		// The EC2 tag lookup timing out says nothing about the cluster name, so this is not
		// the final "cannot verify the configured name" answer.
		_, err := Resolve(t.Context())
		assert.ErrorIs(t, err, ErrNotDetermined)
		assert.NotErrorIs(t, err, ErrClusterUnverified)
	})
}

func TestResolveCoalescesColdRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 200 node Agents ask a Cluster Agent that just started. They share one EC2 tag
		// lookup (IMDS, then DescribeTags) instead of making 200.
		state := stub(t, "eks", "", nil, "orders")
		release := make(chan struct{})
		var lookups atomic.Int32
		ec2ClusterNames = func(context.Context) ([]string, error) {
			lookups.Add(1)
			<-release
			return []string{"Orders_Prod"}, nil
		}

		var wg sync.WaitGroup
		for range 200 {
			wg.Go(func() {
				_, err := Resolve(t.Context())
				assert.NoError(t, err)
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		assert.Equal(t, int32(1), lookups.Load())
		assert.Equal(t, "Orders_Prod", state.requested)
	})
}

func TestResolveCachesTimedOutLookupBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub(t, "eks", "", nil, "orders")
		var lookups atomic.Int32
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			lookups.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}

		_, _ = Resolve(t.Context())
		_, _ = Resolve(t.Context())
		assert.Equal(t, int32(1), lookups.Load(), "a timed out lookup is not repeated right away")

		time.Sleep(clusterNameTimeoutTTL + time.Second)
		_, _ = Resolve(t.Context())
		assert.Equal(t, int32(2), lookups.Load(), "but it is tried again soon")
	})
}

func TestResolveStaysWithinNodeRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Every step hangs. The whole resolve still answers before the node Agent's 3s
		// ResponseHeaderTimeout, so the node gets an answer it can act on.
		stub(t, "", "", nil, "orders")
		detectDistribution = func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}
		start := time.Now()
		_, err := Resolve(t.Context())
		assert.ErrorIs(t, err, ErrNotDetermined)
		assert.Equal(t, resolveBudget, time.Since(start))
		assert.Less(t, resolveBudget, 3*time.Second)
		// Let the resolve end in the background before stubbing again.
		synctest.Wait()

		stub(t, "eks", "", nil, "orders")
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		resolveIdentityByKey = func(ctx context.Context, _ string, _ []byte) (*eks.ClusterIdentity, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start = time.Now()
		_, err = Resolve(t.Context())
		require.Error(t, err)
		assert.LessOrEqual(t, time.Since(start), resolveBudget)
		synctest.Wait()
	})
}

func TestResolveRecoversPanics(t *testing.T) {
	// singleflight.DoChan re-panics in a new goroutine, which would crash the Cluster Agent.
	stub(t, "eks", "orders", nil, "orders")
	resolveIdentityByKey = func(context.Context, string, []byte) (*eks.ClusterIdentity, error) {
		panic("boom")
	}
	identity, err := Resolve(t.Context())
	assert.Nil(t, identity)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestResolveRechecksEC2NameAfterClusterMismatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An EC2 tag name that verifies against another cluster's CA must not stay cached
		// forever, nor be looked up again on every resolve.
		state := stub(t, "eks", "Orders_Old", nil, "")
		resolveIdentityByKey = func(_ context.Context, name string, _ []byte) (*eks.ClusterIdentity, error) {
			state.requested = name
			state.resolveCall++
			return nil, fmt.Errorf("verify %s: %w", name, eks.ErrClusterMismatch)
		}
		for range 3 {
			_, err := Resolve(t.Context())
			require.ErrorIs(t, err, eks.ErrClusterMismatch)
		}
		assert.Equal(t, 1, state.ec2Lookups, "the name is kept for a while")
		assert.Equal(t, 3, state.resolveCall, "with no other name, nothing else is asked")

		// Resolves in between do not push the lookup back.
		time.Sleep(clusterNameRetryTTL / 2)
		_, _ = Resolve(t.Context())
		time.Sleep(clusterNameRetryTTL/2 + time.Second)
		_, err := Resolve(t.Context())
		require.ErrorIs(t, err, eks.ErrClusterMismatch)
		assert.Equal(t, 2, state.ec2Lookups, "and looked up again after clusterNameRetryTTL")
	})
}

func TestResolveTreatsCertificateLessCAAsUnreadable(t *testing.T) {
	for name, ca := range map[string][]byte{
		"empty":       {},
		"no PEM":      []byte("not a certificate"),
		"other block": []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"),
	} {
		t.Run(name, func(t *testing.T) {
			// With the EC2 tag name, the identity is resolved without the CA check rather
			// than failing every lookup as a mismatch.
			state := stub(t, "eks", "Orders_Prod", nil, "orders")
			readClusterCA = func() ([]byte, error) { return ca, nil }
			_, err := Resolve(t.Context())
			require.NoError(t, err)
			assert.Nil(t, state.requestedCA)

			// With only the configured name, it cannot be verified.
			state = stub(t, "eks", "", errors.New("no ec2 tags"), "orders")
			readClusterCA = func() ([]byte, error) { return ca, nil }
			_, err = Resolve(t.Context())
			assert.ErrorIs(t, err, ErrClusterUnverified)
			assert.Equal(t, 0, state.resolveCall)
		})
	}
}

func TestClusterNamesFromEC2TagsAreInTheSameOrderEveryTime(t *testing.T) {
	orig := ec2Tags
	t.Cleanup(func() { ec2Tags = orig })
	for _, tags := range [][]string{
		{"kubernetes.io/cluster/zeta:shared", "Name:node", "kubernetes.io/cluster/alpha:owned"},
		{"kubernetes.io/cluster/alpha:owned", "kubernetes.io/cluster/zeta:shared", "kubernetes.io/cluster/zeta:owned"},
	} {
		ec2Tags = func(context.Context) ([]string, error) { return tags, nil }
		names, err := clusterNamesFromEC2Tags(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha", "zeta"}, names)
	}

	ec2Tags = func(context.Context) ([]string, error) { return []string{"Name:node"}, nil }
	_, err := clusterNamesFromEC2Tags(t.Context())
	assert.Error(t, err)
}

// stubClusters makes resolveIdentityByKey answer only for current: a name in stale is another
// cluster (its CA does not match), any other name is no cluster at all.
func stubClusters(state *stubState, current string, stale ...string) *[]string {
	var asked []string
	resolveIdentityByKey = func(_ context.Context, name string, clusterCA []byte) (*eks.ClusterIdentity, error) {
		asked = append(asked, name)
		state.requested, state.requestedCA = name, clusterCA
		state.resolveCall++
		switch {
		case name == current:
			return &eks.ClusterIdentity{ClusterName: name, ClusterARN: "arn:aws:eks:us-west-2:123456789012:cluster/" + name, AccountID: "123456789012", Region: "us-west-2"}, nil
		case slices.Contains(stale, name):
			return nil, fmt.Errorf("verify %s: %w", name, eks.ErrClusterMismatch)
		default:
			return nil, fmt.Errorf("describe EKS cluster %q: %w", name, notFoundError)
		}
	}
	return &asked
}

// codedError is an EKS API error as pkg/util/eks returns it.
type codedError string

func (e codedError) Error() string     { return string(e) + ": from EKS" }
func (e codedError) ErrorCode() string { return string(e) }

var notFoundError = codedError("ResourceNotFoundException")

func TestResolveTriesTheOtherEC2TagAfterAStaleTagSortsFirst(t *testing.T) {
	// The node carries the tag of an older cluster, which sorts before the current one.
	state := stub(t, "eks", "", nil, "")
	ec2ClusterNames = func(context.Context) ([]string, error) {
		state.ec2Lookups++
		return []string{"orders-blue", "orders-green"}, nil
	}
	asked := stubClusters(state, "orders-green", "orders-blue")

	identity, err := Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "arn:aws:eks:us-west-2:123456789012:cluster/orders-green", identity.ClusterARN)
	assert.Equal(t, []string{"orders-blue", "orders-green"}, *asked)
	assert.Equal(t, testClusterCA, state.requestedCA, "the other tag is used only when it passes the CA check")

	// The name that passed is remembered, so later resolves go straight to it.
	*asked = nil
	identity, err = Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "orders-green", identity.ClusterName)
	assert.Equal(t, []string{"orders-green"}, *asked)
	assert.Equal(t, 1, state.ec2Lookups)
}

func TestResolveTriesTheConfiguredNameAfterAStaleEC2Tag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Two cluster tags, the stale one first, and neither is this cluster's current name
		// as EKS knows it; the configured name is.
		state := stub(t, "eks", "", nil, "orders-green")
		ec2ClusterNames = func(context.Context) ([]string, error) {
			state.ec2Lookups++
			return []string{"orders-blue", "orders-old"}, nil
		}
		asked := stubClusters(state, "orders-green", "orders-blue")

		identity, err := Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "orders-green", identity.ClusterName)
		assert.Equal(t, []string{"orders-blue", "orders-old", "orders-green"}, *asked)
		assert.Equal(t, testClusterCA, state.requestedCA, "the configured name must pass the CA check")

		// It passed the CA check, so it is kept for good and the stale names are not asked
		// again, also after clusterNameRetryTTL.
		time.Sleep(clusterNameRetryTTL + time.Second)
		*asked = nil
		_, err = Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []string{"orders-green"}, *asked)
		assert.Equal(t, 1, state.ec2Lookups, "the EC2 tags are not looked up again")
	})
}

func TestResolveDoesNotUseAConfiguredNameThatFailsTheCACheck(t *testing.T) {
	state := stub(t, "eks", "orders-blue", nil, "orders-other")
	asked := stubClusters(state, "orders-green", "orders-blue", "orders-other")

	_, err := Resolve(t.Context())
	require.ErrorIs(t, err, eks.ErrClusterMismatch, "the discovered name's failure is returned")
	assert.Contains(t, err.Error(), "orders-blue")
	assert.Equal(t, []string{"orders-blue", "orders-other"}, *asked)
}

func TestResolveDoesNotTryOtherNamesWithoutTheClusterCA(t *testing.T) {
	state := stub(t, "eks", "", nil, "orders-green")
	ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"orders-blue", "orders-green"}, nil }
	readClusterCA = func() ([]byte, error) { return nil, os.ErrNotExist }
	asked := stubClusters(state, "orders-green")

	// Without the CA the first EC2 tag name is used as is; there is no check to pick another.
	_, err := Resolve(t.Context())
	require.Error(t, err)
	assert.Equal(t, []string{"orders-blue"}, *asked)
	assert.Nil(t, state.requestedCA)
}

func TestResolveDoesNotTryOtherNamesAfterFailuresAnyNameWouldHit(t *testing.T) {
	for _, failure := range []error{
		codedError("ThrottlingException"),
		fmt.Errorf("%w: DescribeCluster returned no ARN", eks.ErrInvalidClusterIdentity),
		errors.New("dial tcp: connection refused"),
	} {
		stub(t, "eks", "", nil, "orders-green")
		ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"orders-blue", "orders-green"}, nil }
		var asked []string
		resolveIdentityByKey = func(_ context.Context, name string, _ []byte) (*eks.ClusterIdentity, error) {
			asked = append(asked, name)
			return nil, fmt.Errorf("describe EKS cluster %q: %w", name, failure)
		}
		_, err := Resolve(t.Context())
		require.ErrorIs(t, err, failure)
		assert.Equal(t, []string{"orders-blue"}, asked, "%v says nothing about the name", failure)
	}
}

func TestResolveTriesTheOtherEC2TagAfterAccessDenied(t *testing.T) {
	// eks:DescribeCluster scoped to this cluster denies the stale cluster's name.
	state := stub(t, "eks", "", nil, "")
	ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"orders-blue", "orders-green"}, nil }
	asked := stubClusters(state, "orders-green")
	stale := resolveIdentityByKey
	resolveIdentityByKey = func(ctx context.Context, name string, clusterCA []byte) (*eks.ClusterIdentity, error) {
		if name == "orders-blue" {
			*asked = append(*asked, name)
			return nil, fmt.Errorf("describe EKS cluster %q: %w", name, codedError("AccessDeniedException"))
		}
		return stale(ctx, name, clusterCA)
	}
	identity, err := Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "orders-green", identity.ClusterName)
	assert.Equal(t, []string{"orders-blue", "orders-green"}, *asked)
	assert.Equal(t, testClusterCA, state.requestedCA)
}

func TestResolveRechecksEC2NameThatNamesNoCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A deleted cluster's tag, and nothing else passes: the name is looked up again later,
		// so a fixed tag is picked up.
		state := stub(t, "eks", "orders-deleted", nil, "")
		stubClusters(state, "orders-green")
		_, err := Resolve(t.Context())
		require.ErrorIs(t, err, notFoundError)
		time.Sleep(clusterNameRetryTTL + time.Second)
		ec2ClusterNames = func(context.Context) ([]string, error) {
			state.ec2Lookups++
			return []string{"orders-green"}, nil
		}
		identity, err := Resolve(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "orders-green", identity.ClusterName)
		assert.Equal(t, 2, state.ec2Lookups)
	})
}

func TestResolveAsksAConfiguredNameThatIsAlsoAnEC2TagOnce(t *testing.T) {
	for name, configured := range map[string]string{"another tag": "orders-green", "the first tag": "orders-blue"} {
		t.Run(name, func(t *testing.T) {
			state := stub(t, "eks", "", nil, configured)
			ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"orders-blue", "orders-green"}, nil }
			asked := stubClusters(state, "orders-green", "orders-blue")
			_, err := Resolve(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []string{"orders-blue", "orders-green"}, *asked)
		})
	}
}

func TestResolveStopsTryingNamesWhenTheBudgetEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// resolve is called directly, so the result is resolve's own and not Resolve's timer.
		stub(t, "eks", "", nil, "orders-green")
		ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"a", "b", "c"}, nil }
		var asked []string
		resolveIdentityByKey = func(ctx context.Context, name string, _ []byte) (*eks.ClusterIdentity, error) {
			asked = append(asked, name)
			if name == "a" {
				return nil, eks.ErrClusterMismatch
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(t.Context(), resolveBudget)
		defer cancel()
		_, err := resolve(ctx)
		require.ErrorIs(t, err, ErrNotDetermined)
		assert.NotErrorIs(t, err, eks.ErrClusterMismatch)
		assert.Equal(t, []string{"a", "b"}, asked, "no name is tried after the budget ends")
	})
}

func TestResolveFallbackStaysWithinTheResolveBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub(t, "eks", "", nil, "orders-green")
		ec2ClusterNames = func(context.Context) ([]string, error) { return []string{"orders-blue", "orders-green"}, nil }
		var mu sync.Mutex
		var asked []string
		resolveIdentityByKey = func(ctx context.Context, name string, _ []byte) (*eks.ClusterIdentity, error) {
			mu.Lock()
			asked = append(asked, name)
			mu.Unlock()
			if name == "orders-blue" {
				return nil, eks.ErrClusterMismatch
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		_, err := Resolve(t.Context())
		assert.ErrorIs(t, err, ErrNotDetermined, "running out of time on a fallback is not final")
		assert.LessOrEqual(t, time.Since(start), resolveBudget)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"orders-blue", "orders-green"}, asked)
	})
}

func TestResolveLeavesDescribeClusterItsShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A slow IMDS must not starve DescribeCluster of the resolve budget.
		stub(t, "eks", "", nil, "orders")
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var left time.Duration
		resolveIdentityByKey = func(ctx context.Context, name string, _ []byte) (*eks.ClusterIdentity, error) {
			deadline, _ := ctx.Deadline()
			left = time.Until(deadline)
			return &eks.ClusterIdentity{ClusterName: name, ClusterARN: "arn:aws:eks:us-west-2:123456789012:cluster/" + name}, nil
		}
		_, err := Resolve(t.Context())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, left, describeClusterReserve)
	})
}

func TestResolveOwnTimeoutIsNotDeterminedYet(t *testing.T) {
	// A DescribeCluster that ran out of the resolve budget can succeed on the next resolve,
	// which pkg/util/eks allows a couple of seconds later, so nodes may ask again.
	stub(t, "eks", "orders", nil, "orders")
	resolveIdentityByKey = func(context.Context, string, []byte) (*eks.ClusterIdentity, error) {
		return nil, fmt.Errorf("describe EKS cluster %q: %w", "orders", context.DeadlineExceeded)
	}
	_, err := Resolve(t.Context())
	assert.ErrorIs(t, err, ErrNotDetermined)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestResolveSelfNodeForbiddenOrNotFoundIsFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := schema.GroupResource{Resource: "nodes"}
		for name, nodeErr := range map[string]error{
			"forbidden": apierrors.NewForbidden(nodes, "node-1", errors.New("RBAC: access denied")),
			"not found": apierrors.NewNotFound(nodes, "node-1"),
		} {
			// The Cluster Agent's RBAC does not allow reading its node, or the node is gone.
			// Asking again a second later gets the same answer, so it is final for nodes and
			// remembered, not looked up on every node request.
			stub(t, "eks", "orders", nil, "orders")
			var lookups atomic.Int32
			detectDistribution = func(context.Context) (string, error) {
				lookups.Add(1)
				return "", fmt.Errorf("self node: %w", nodeErr)
			}
			for range 3 {
				_, err := Resolve(t.Context())
				require.Error(t, err, name)
				assert.NotErrorIs(t, err, ErrNotDetermined, name)
			}
			assert.Equal(t, int32(1), lookups.Load(), name)

			time.Sleep(distributionFailureTTL + time.Millisecond)
			_, _ = Resolve(t.Context())
			assert.Equal(t, int32(2), lookups.Load(), name)
		}
	})
}

func TestResolveRemembersNotDeterminedBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The API server is not reachable yet. A burst of node requests makes one lookup.
		stub(t, "eks", "orders", nil, "orders")
		var lookups atomic.Int32
		detectDistribution = func(context.Context) (string, error) {
			lookups.Add(1)
			return "", errors.New("node name from apiserver: could not connect to the apiserver")
		}
		for range 3 {
			_, err := Resolve(t.Context())
			assert.ErrorIs(t, err, ErrNotDetermined)
		}
		assert.Equal(t, int32(1), lookups.Load())

		time.Sleep(notDeterminedTTL + time.Millisecond)
		_, _ = Resolve(t.Context())
		assert.Equal(t, int32(2), lookups.Load())
		assert.Less(t, notDeterminedTTL, 5*time.Second)
	})
}

func TestResolveIsNoLongerNotDeterminedAfterStartup(t *testing.T) {
	// Once the Cluster Agent has been up for a while, a missing answer is not a startup state
	// any more, and nodes stop waiting for it.
	stub(t, "eks", "orders", nil, "orders")
	clusterAgentUptime = func() time.Duration { return notDeterminedPeriod + time.Second }
	detectDistribution = func(context.Context) (string, error) {
		return "", errors.New("node name from apiserver: could not connect to the apiserver")
	}
	_, err := Resolve(t.Context())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotDetermined)

	clusterAgentUptime = func() time.Duration { return notDeterminedPeriod - time.Second }
	cache.Cache.Delete(distributionFailureKey)
	_, err = Resolve(t.Context())
	assert.ErrorIs(t, err, ErrNotDetermined)
}

func TestResolveBoundIsHardWhenAStepIgnoresItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// HostNodeName connects through GetAPIClient, which does not take a ctx. The node's
		// request still gets an answer at resolveBudget.
		stub(t, "eks", "orders", nil, "orders")
		detectDistribution = func(context.Context) (string, error) {
			time.Sleep(10 * time.Second)
			return "eks", nil
		}
		start := time.Now()
		_, err := Resolve(t.Context())
		assert.ErrorIs(t, err, ErrNotDetermined)
		assert.Equal(t, resolveBudget, time.Since(start))
		// Let the background resolve end before the bubble does.
		time.Sleep(10 * time.Second)
		synctest.Wait()
	})
}

func TestResolveTimedOutLookupWithoutAnyNameIsNotDeterminedYet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The EC2 tags may hold the name and no cluster_name is configured: a timed out lookup
		// is not the final "no cluster name" answer.
		state := stub(t, "eks", "", nil, "")
		ec2ClusterNames = func(ctx context.Context) ([]string, error) {
			state.ec2Lookups++
			<-ctx.Done()
			return nil, ctx.Err()
		}
		_, err := Resolve(t.Context())
		assert.ErrorIs(t, err, ErrNotDetermined)
		assert.NotErrorIs(t, err, ErrClusterNameUnavailable)

		// A lookup that answered with no tag is final.
		stub(t, "eks", "", errors.New("no kubernetes.io/cluster tag"), "")
		_, err = Resolve(t.Context())
		assert.ErrorIs(t, err, ErrClusterNameUnavailable)
	})
}

func TestResolveWarnsOnceAboutItsOwnNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Missing RBAC to read its own node is logged at Warn once per process, then at Debug
		// on each later lookup every distributionFailureTTL.
		stub(t, "eks", "orders", nil, "orders")
		ownNodeWarned = sync.Once{}
		t.Cleanup(func() { ownNodeWarned = sync.Once{} })
		detectDistribution = func(context.Context) (string, error) {
			return "", fmt.Errorf("self node: %w", apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node-1", errors.New("RBAC")))
		}
		var buf bytes.Buffer
		logger, err := log.LoggerFromWriterWithMinLevelAndLvlFuncMsgFormat(&buf, log.WarnLvl)
		require.NoError(t, err)
		log.SetupLogger(logger, "warn")
		t.Cleanup(func() { log.SetupLogger(log.Default(), "off") })
		for range 3 {
			_, _ = Resolve(t.Context())
			time.Sleep(distributionFailureTTL + time.Second)
		}
		log.Flush()
		assert.Equal(t, 1, strings.Count(buf.String(), "WARN"), buf.String())
	})
}

func TestResolveOwnTimeoutIsFinalAfterStartup(t *testing.T) {
	// After the Cluster Agent's first minute nothing is "not determined yet", the resolve's own
	// timeout included, although pkg/util/eks asks EKS again 2s later: nodes do not wait for a
	// Cluster Agent that has been up for a while. Its expiry is not passed on, so the handler
	// marks the answer final.
	stub(t, "eks", "orders", nil, "orders")
	eks.CacheFailureForTest(t, "orders", testClusterCA, fmt.Errorf("describe EKS cluster: %w", context.DeadlineExceeded), 2*time.Second)
	resolveIdentityByKey = eks.GetClusterIdentity

	_, err := Resolve(t.Context())
	require.ErrorIs(t, err, ErrNotDetermined, "in the first minute")
	_, cached := eks.RetryIn(err)
	assert.True(t, cached)

	clusterAgentUptime = func() time.Duration { return notDeterminedPeriod + time.Second }
	_, err = Resolve(t.Context())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotDetermined)
	_, cached = eks.RetryIn(err)
	assert.False(t, cached, "final after the first minute")
}
