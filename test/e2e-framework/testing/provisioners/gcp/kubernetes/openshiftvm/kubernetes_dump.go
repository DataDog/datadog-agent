// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package gcpopenshiftvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"k8s.io/client-go/tools/clientcmd"

	kubecomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/gcp"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	k8sutils "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/k8s"
	sshutils "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/ssh"
)

const (
	computeAPIBaseURL    = "https://compute.googleapis.com/compute/v1"
	computeReadonlyScope = "https://www.googleapis.com/auth/compute.readonly"
)

type computeInstanceList struct {
	Items         []*computeInstance `json:"items"`
	NextPageToken string             `json:"nextPageToken"`
}

type computeInstance struct {
	Name              string                     `json:"name"`
	NetworkInterfaces []*computeNetworkInterface `json:"networkInterfaces"`
}

type computeNetworkInterface struct {
	NetworkIP string `json:"networkIP"`
}

func quotaProjectID(creds *google.Credentials) string {
	if qp := os.Getenv("GOOGLE_CLOUD_QUOTA_PROJECT"); qp != "" {
		return qp
	}
	if creds == nil || len(creds.JSON) == 0 {
		return ""
	}
	var raw struct {
		QuotaProjectID string `json:"quota_project_id"`
	}
	if err := json.Unmarshal(creds.JSON, &raw); err != nil {
		return ""
	}
	return raw.QuotaProjectID
}

func fetchInstancesPage(ctx context.Context, client *http.Client, endpoint, quotaProject string) (*computeInstanceList, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build GCP instances request: %w", err)
	}
	if quotaProject != "" {
		req.Header.Set("X-Goog-User-Project", quotaProject)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to find the VM running openshift: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("failed to find the VM running openshift: GCP API returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var list computeInstanceList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("failed to decode GCP instances response: %w", err)
	}
	return &list, nil
}

func findOpenshiftInstance(ctx context.Context, client *http.Client, baseURL, project, zone, filter, quotaProject string) (string, string, error) {
	base := fmt.Sprintf("%s/projects/%s/zones/%s/instances",
		strings.TrimRight(baseURL, "/"),
		url.PathEscape(project),
		url.PathEscape(zone),
	)

	pageToken := ""
	for {
		params := url.Values{}
		params.Set("filter", filter)
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}

		list, err := fetchInstancesPage(ctx, client, base+"?"+params.Encode(), quotaProject)
		if err != nil {
			return "", "", err
		}

		for _, inst := range list.Items {
			if inst == nil {
				continue
			}
			if len(inst.NetworkInterfaces) == 0 {
				return "", "", fmt.Errorf("the VM %s has 0 interfaces... can't reach for kube config file", inst.Name)
			}
			if inst.NetworkInterfaces[0] == nil {
				return "", "", fmt.Errorf("the VM %s has 1 interface but it's nil :-( can't connect to the VM", inst.Name)
			}
			return inst.Name, inst.NetworkInterfaces[0].NetworkIP, nil
		}

		if list.NextPageToken == "" {
			return "", "", fmt.Errorf("failed to find gcp vm using filter '%s' in project: %s, in zone: %s, no vm found", filter, project, zone)
		}
		pageToken = list.NextPageToken
	}
}

// DumpOpenshiftClusterState finds the OpenShift VM in GCP for the given stack name and dumps its cluster state.
func DumpOpenshiftClusterState(ctx context.Context, name string) (ret string, err error) {
	var out strings.Builder
	defer func() {
		ret = out.String()
	}()

	fmt.Fprintf(&out, "\nstack name: '%s'\n", name)

	// Create GCP client using default provided env var GOOGLE_APPLICATION_CREDENTIALS
	creds, err := google.FindDefaultCredentials(ctx, computeReadonlyScope)
	if err != nil {
		gcpEnvVarContent := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
		err = fmt.Errorf(
			"failed to init GCP instance client using env var GOOGLE_APPLICATION_CREDENTIALS (content=%s) : %w", gcpEnvVarContent, err)
		return
	}
	gcpClient := oauth2.NewClient(ctx, creds.TokenSource)

	// search for the unique instance using labels: managed-by, stack name and unique label on the vm 'kube-provider'
	// to prevent returning the fakeintake vm and only return the vm running openshift.
	instanceFilter := "(labels.managed-by=pulumi) (labels.stack=" + name + ") (labels.kube-provider=openshift)"
	project, zone := gcp.DefaultProjectAndZone(strings.Split(runner.GetProfile().EnvironmentNames(), ","))
	vmName, vmIP, err := findOpenshiftInstance(ctx, gcpClient, computeAPIBaseURL, project, zone, instanceFilter, quotaProjectID(creds))
	if err != nil {
		return
	}

	fmt.Fprintf(&out, "Found gcp vm running openshift: %s - IP: %s\n", vmName, vmIP)

	// get the kubeconfig file from the VM using ssh
	var errs []error

	sshClient, err := sshutils.SshConnectToInstance(vmIP, "22", "gce")
	if err != nil {
		err = fmt.Errorf("failed to ssh to the VM %s can't extract cluster status: %w", vmName, err)
		errs = append(errs, err)
		return
	}
	defer sshClient.Close()

	sshOutput, err := sshutils.SshRunCommand(
		sshClient,
		"cat ~/.crc/machines/crc/kubeconfig",
		&out,
	)
	if err != nil {
		err = fmt.Errorf("failed to read kubeconfig: %w", err)
		err = errors.Join(append(errs, err)...)
		return
	}

	kubeConfig, err := clientcmd.Load(sshOutput)
	if err != nil {
		err = fmt.Errorf("failed to load kubeconfig: %w", err)
		err = errors.Join(append(errs, err)...)
		return
	}
	if err = kubecomp.OpenShiftKubeconfigForVM(kubeConfig, vmIP); err != nil {
		err = errors.Join(append(errs, err)...)
		return
	}

	// use the global k8s dump cluster function to dump the cluster state to help debug
	err = k8sutils.DumpK8sClusterState(ctx, kubeConfig, &out)
	if err != nil {
		err = fmt.Errorf("failed to dump cluster state: %w", err)
		errs = append(errs, err)
	}

	return
}
