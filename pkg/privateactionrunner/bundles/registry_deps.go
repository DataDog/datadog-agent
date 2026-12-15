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

// RegistryDeps contains the services used to construct action bundles.
// Each build variant registers its supported bundles using these dependencies.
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
