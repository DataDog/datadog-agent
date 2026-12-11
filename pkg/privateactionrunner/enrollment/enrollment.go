// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	configModel "github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/modes"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/regions"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
)

const defaultIdentityFileName = "privateactionrunner_private_identity.json"

// Result contains the result of a successful enrollment
type Result struct {
	PrivateKey    *ecdsa.PrivateKey
	URN           string
	Hostname      string
	RunnerName    string
	OrchClusterID string
	APIKeyHash    string
	WIFOrgUUID    string
	WIFSite       string
	// EncryptionKey is generated when the identity is first persisted, so a new
	// identity always comes with a new encryption key.
	EncryptionKey *runnerkey.Key
}

type AgentIdentifier struct {
	Hostname      string
	OrchClusterID string
}

type PersistedIdentity struct {
	PrivateKey    string `json:"private_key"`
	URN           string `json:"urn"`
	Hostname      string `json:"hostname,omitempty"`
	OrchClusterID string `json:"orch_cluster_id,omitempty"`
	// Hashed rather than stored raw, to avoid persisting a second live credential.
	APIKeyHash string `json:"api_key_hash,omitempty"`
	// The configured WIF organization and site used for successful enrollment.
	WIFOrgUUID string `json:"wif_org_uuid,omitempty"`
	WIFSite    string `json:"wif_site,omitempty"`
	// The runner's HPKE encryption key, encoded by runnerkey. Missing for identities
	// persisted before the encryption key existed.
	EncryptionPrivateKey string `json:"encryption_private_key,omitempty"`
}

// ensureEncryptionKey generates the encryption key of a new identity and returns it encoded.
func ensureEncryptionKey(result *Result) (string, error) {
	if result.EncryptionKey == nil {
		key, err := runnerkey.Generate()
		if err != nil {
			return "", err
		}
		result.EncryptionKey = key
	}
	return result.EncryptionKey.Encode()
}

func HashAPIKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// GetAgentIdentifier returns the identifier for the current agent.
// Hostname is always populated. For the cluster agent, OrchClusterID is also populated (required).
func GetAgentIdentifier(ctx context.Context, hostnameGetter hostnameinterface.Component) (*AgentIdentifier, error) {
	hostname, err := hostnameGetter.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %w", err)
	}
	agentIdentifier := &AgentIdentifier{Hostname: hostname}
	if flavor.GetFlavor() == flavor.ClusterAgent {
		orchClusterID, err := clustername.GetClusterID()
		if err != nil || orchClusterID == "" {
			return nil, fmt.Errorf("failed to get orchestrator cluster ID for cluster agent: %w", err)
		}
		agentIdentifier.OrchClusterID = orchClusterID
	}
	return agentIdentifier, nil
}

// ShouldReenroll reports whether the saved identity no longer matches the current hostname or api_key.
func ShouldReenroll(agentIdentifier *AgentIdentifier, identity *PersistedIdentity, currentAPIKey string) bool {
	if identity == nil {
		return false
	}
	if identity.Hostname != "" && identity.Hostname != agentIdentifier.Hostname {
		log.Infof("Saved identity hostname does not match current hostname, re-enrolling")
		return true
	}
	if identity.APIKeyHash != "" && identity.APIKeyHash != HashAPIKey(currentAPIKey) {
		log.Infof("Configured api_key does not match the one used for the saved identity, re-enrolling")
		return true
	}
	return false
}

// MatchesPAROverrides reports whether an identity can be reused with explicit PAR overrides.
// Legacy identities retain their existing reuse behavior when no overrides are configured.
func (identity *PersistedIdentity) MatchesPAROverrides(cfg configModel.Reader) bool {
	if strings.TrimSpace(cfg.GetString(par.APIKey)) != "" && identity.WIFOrgUUID != "" {
		return false
	}
	if strings.TrimSpace(cfg.GetString(par.RunnerSite)) != "" {
		parts, err := util.ParseRunnerURN(identity.URN)
		return err == nil && parts.Region == regions.GetRegionFromDDSite(par.Site(cfg))
	}
	return true
}

// SelfEnroll performs self-registration using API key + application key.
func SelfEnroll(
	ctx context.Context,
	cfg configModel.Reader,
	ddSite,
	runnerNamePrefix,
	apiKey,
	appKey string,
	agentIdentifier *AgentIdentifier,
	extraHeaders map[string]string,
) (*Result, error) {
	agentFlavor := flavor.GetFlavor()

	now := time.Now().UTC()
	formattedTime := now.Format("20060102150405")
	runnerName := runnerNamePrefix + "-" + formattedTime

	privateJwk, publicJwk, err := util.GenerateKeys()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}

	endpoint, err := par.APIBaseURL(cfg, ddSite)
	if err != nil {
		return nil, err
	}
	publicClient := opms.NewPublicClient(cfg, endpoint, extraHeaders)

	runnerModes := []modes.Mode{modes.ModePull}

	// The cluster agent is a deployment not tied to a specific host, so hostname is not sent.
	enrollmentHostname := agentIdentifier.Hostname
	if agentFlavor == flavor.ClusterAgent {
		enrollmentHostname = ""
	}

	createRunnerResponse, err := publicClient.EnrollWithApiKey(
		ctx,
		apiKey,
		appKey,
		runnerName,
		runnerModes,
		publicJwk,
		enrollmentHostname,
		agentIdentifier.OrchClusterID,
		agentFlavor,
	)
	if err != nil {
		return nil, fmt.Errorf("enrollment API call failed: %w", err)
	}

	region := regions.GetRegionFromDDSite(ddSite)
	urn := util.MakeRunnerURN(region, createRunnerResponse.OrgID, createRunnerResponse.RunnerID)

	return &Result{
		PrivateKey:    privateJwk.Key.(*ecdsa.PrivateKey),
		URN:           urn,
		Hostname:      enrollmentHostname,
		RunnerName:    runnerName,
		OrchClusterID: agentIdentifier.OrchClusterID,
		APIKeyHash:    HashAPIKey(apiKey),
	}, nil
}

// Enroll performs self-enrollment using config and an agent identifier.
func Enroll(ctx context.Context, cfg configModel.Reader, agentIdentifier *AgentIdentifier) (*Result, error) {
	ddSite := par.Site(cfg)
	apiKey := par.EnrollmentAPIKey(cfg)
	extraHeaders := cfg.GetStringMapString(par.OPMSExtraHeaders)

	runnerNamePrefix := getRunnerNamePrefix(ctx, agentIdentifier)
	if cfg.GetBool(par.APIKeyOnlyEnrollment) {
		return SelfEnrollApiKeyOnly(ctx, cfg, ddSite, runnerNamePrefix, apiKey, agentIdentifier, extraHeaders)
	}
	appKey := cfg.GetString("app_key")
	return SelfEnroll(ctx, cfg, ddSite, runnerNamePrefix, apiKey, appKey, agentIdentifier, extraHeaders)
}

func getRunnerNamePrefix(ctx context.Context, agentIdentifier *AgentIdentifier) string {
	runnerNamePrefix := agentIdentifier.Hostname
	if flavor.GetFlavor() == flavor.ClusterAgent {
		if clusterName := clustername.GetClusterName(ctx, agentIdentifier.Hostname); clusterName != "" {
			runnerNamePrefix = clusterName
		} else {
			log.Warnf("Cluster name not found, falling back to hostname '%s' for cluster agent enrollment", agentIdentifier.Hostname)
		}
	}

	return runnerNamePrefix
}

// SelfEnrollApiKeyOnly performs self-registration using only an API key (no application key).
func SelfEnrollApiKeyOnly(
	ctx context.Context,
	cfg configModel.Reader,
	ddSite,
	runnerNamePrefix,
	apiKey string,
	agentIdentifier *AgentIdentifier,
	extraHeaders map[string]string,
) (*Result, error) {
	agentFlavor := flavor.GetFlavor()

	now := time.Now().UTC()
	formattedTime := now.Format("20060102150405")
	runnerName := runnerNamePrefix + "-" + formattedTime

	privateJwk, publicJwk, err := util.GenerateKeys()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}

	endpoint, err := par.APIBaseURL(cfg, ddSite)
	if err != nil {
		return nil, err
	}
	publicClient := opms.NewPublicClient(cfg, endpoint, extraHeaders)

	runnerModes := []modes.Mode{modes.ModePull}

	enrollmentHostname := agentIdentifier.Hostname
	if agentFlavor == flavor.ClusterAgent {
		enrollmentHostname = ""
	}

	createRunnerResponse, err := publicClient.EnrollWithApiKeyOnly(
		ctx,
		apiKey,
		runnerName,
		runnerModes,
		publicJwk,
		enrollmentHostname,
		agentIdentifier.OrchClusterID,
		agentFlavor,
	)
	if err != nil {
		return nil, fmt.Errorf("enrollment API call failed: %w", err)
	}

	region := regions.GetRegionFromDDSite(ddSite)
	urn := util.MakeRunnerURN(region, createRunnerResponse.OrgID, createRunnerResponse.RunnerID)

	return &Result{
		PrivateKey:    privateJwk.Key.(*ecdsa.PrivateKey),
		URN:           urn,
		Hostname:      enrollmentHostname,
		RunnerName:    runnerName,
		OrchClusterID: agentIdentifier.OrchClusterID,
		APIKeyHash:    HashAPIKey(apiKey),
	}, nil
}
