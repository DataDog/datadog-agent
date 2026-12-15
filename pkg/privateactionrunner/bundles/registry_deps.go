// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privatebundles

import (
	"net/http"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactions "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	pcapuploader "github.com/DataDog/datadog-agent/comp/networkpcap/uploader/def"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/rcclient"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
)

// RegistryDeps supplies the services required by the bundle dependency interfaces.
type RegistryDeps struct {
	HTTPClient      *http.Client
	RCClient        rcclient.Client
	Traceroute      traceroute.Component
	EventPlatform   eventplatform.Component
	PcapUploader    pcapuploader.Component
	Hostname        hostnameinterface.Component
	IPCClient       ipc.HTTPClient
	EncryptionStore *encryptioncontext.Store
	HelmActions     helmactions.Component
	KubeActions     kubeactions.Component
}

var _ Dependencies = RegistryDeps{}

// GetHTTPClient returns the configured HTTPClient service.
func (d RegistryDeps) GetHTTPClient() *http.Client {
	return d.HTTPClient
}

// GetRCClient returns the configured RCClient service.
func (d RegistryDeps) GetRCClient() rcclient.Client {
	return d.RCClient
}

// GetTraceroute returns the configured Traceroute service.
func (d RegistryDeps) GetTraceroute() traceroute.Component {
	return d.Traceroute
}

// GetEventPlatform returns the configured EventPlatform service.
func (d RegistryDeps) GetEventPlatform() eventplatform.Component {
	return d.EventPlatform
}

// GetPcapUploader returns the configured PcapUploader service.
func (d RegistryDeps) GetPcapUploader() pcapuploader.Component {
	return d.PcapUploader
}

// GetHostname returns the configured Hostname service.
func (d RegistryDeps) GetHostname() hostnameinterface.Component {
	return d.Hostname
}

// GetIPCClient returns the configured IPCClient service.
func (d RegistryDeps) GetIPCClient() ipc.HTTPClient {
	return d.IPCClient
}

// GetEncryptionStore returns the configured EncryptionStore service.
func (d RegistryDeps) GetEncryptionStore() *encryptioncontext.Store {
	return d.EncryptionStore
}

// GetHelmActions returns the configured HelmActions service.
func (d RegistryDeps) GetHelmActions() helmactions.Component {
	return d.HelmActions
}

// GetKubeActions returns the configured KubeActions service.
func (d RegistryDeps) GetKubeActions() kubeactions.Component {
	return d.KubeActions
}
