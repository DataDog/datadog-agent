// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package awskubernetes

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os/user"
	"strings"
	"sync"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	awsec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	awsekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	k8sutils "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/k8s"
	sshutils "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/ssh"
)

func DumpEKSClusterState(ctx context.Context, name string) (ret string, err error) {
	var out strings.Builder
	defer func() { ret = out.String() }()

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to load AWS config: %v", err)
	}

	client := awseks.NewFromConfig(cfg)

	clusterDescription, err := client.DescribeCluster(ctx, &awseks.DescribeClusterInput{
		Name: &name,
	})
	if err != nil {
		return "", fmt.Errorf("failed to describe cluster %s: %v", name, err)
	}

	cluster := clusterDescription.Cluster
	if cluster.Status != awsekstypes.ClusterStatusActive {
		return "", fmt.Errorf("EKS cluster %s is not in active state. Current status: %s", name, cluster.Status)
	}

	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters[name] = &clientcmdapi.Cluster{
		Server: *cluster.Endpoint,
	}
	if kubeconfig.Clusters[name].CertificateAuthorityData, err = base64.StdEncoding.DecodeString(*cluster.CertificateAuthority.Data); err != nil {
		return "", fmt.Errorf("failed to decode certificate authority: %v", err)
	}
	kubeconfig.AuthInfos[name] = &clientcmdapi.AuthInfo{
		Exec: &clientcmdapi.ExecConfig{
			APIVersion: "client.authentication.k8s.io/v1beta1",
			Command:    "aws",
			Args: []string{
				"--region",
				cfg.Region,
				"eks",
				"get-token",
				"--cluster-name",
				name,
				"--output",
				"json",
			},
		},
	}
	kubeconfig.Contexts[name] = &clientcmdapi.Context{
		Cluster:  name,
		AuthInfo: name,
	}
	kubeconfig.CurrentContext = name

	err = k8sutils.DumpK8sClusterState(ctx, kubeconfig, &out)
	if err != nil {
		return ret, fmt.Errorf("failed to dump cluster state: %v", err)
	}

	return
}

// DumpKindClusterState dumps the state of the kind-on-VM cluster of the stack name, provisioned with the default
// scenario name. See DumpKindClusterStateOfScenario.
func DumpKindClusterState(ctx context.Context, name string) (ret string, err error) {
	return DumpKindClusterStateOfScenario(ctx, name, "kind")
}

// DumpKindClusterStateOfScenario dumps the state of the kind-on-VM cluster of the Pulumi stack stackName, provisioned
// with the scenario name scenarioName (see kindvm.WithName), by reading its kubeconfig from the VM over SSH.
func DumpKindClusterStateOfScenario(ctx context.Context, stackName, scenarioName string) (ret string, err error) {
	var out strings.Builder
	defer func() { ret = out.String() }()

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to load AWS config: %v", err)
	}
	ec2Client := awsec2.NewFromConfig(cfg)

	user, _ := user.Current()
	// The VM is named by the AWS namer of the scenario: <stack>-aws-<scenario name>.
	instanceName := stackName + "-aws-" + scenarioName
	instancesDescription, err := ec2Client.DescribeInstances(ctx, &awsec2.DescribeInstancesInput{
		Filters: []awsec2types.Filter{
			{
				Name:   pointer.Ptr("tag:managed-by"),
				Values: []string{"pulumi"},
			},
			{
				Name:   pointer.Ptr("tag:username"),
				Values: []string{user.Username},
			},
			{
				Name:   pointer.Ptr("tag:Name"),
				Values: []string{instanceName},
			},
		},
	})
	if err != nil {
		return ret, fmt.Errorf("failed to describe instances: %v", err)
	}

	// instancesDescription.Reservations = []
	if instancesDescription == nil {
		return ret, fmt.Errorf("failed to describe instances, got nil result, err: %w", err)
	} else if len(instancesDescription.Reservations) == 0 {
		return ret, fmt.Errorf("did not find any reservations for cluster %s", instanceName)
	} else if len(instancesDescription.Reservations[0].Instances) != 1 {
		return ret, fmt.Errorf("did not find exactly one instance for cluster %s, found %d instead and %d reservations", instanceName, len(instancesDescription.Reservations[0].Instances), len(instancesDescription.Reservations))
	}

	instanceIP := instancesDescription.Reservations[0].Instances[0].PrivateIpAddress
	if instanceIP == nil {
		return ret, errors.New("failed to get private IP of instance")
	}

	sshClient, err := sshutils.SshConnectToInstance(*instanceIP, "22", "ubuntu")
	if err != nil {
		return ret, fmt.Errorf("failed to dial SSH server %s: %v", *instanceIP, err)
	}
	defer sshClient.Close()

	sshSession, err := sshClient.NewSession()
	if err != nil {
		return ret, fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer sshSession.Close()

	stdout, err := sshSession.StdoutPipe()
	if err != nil {
		return ret, fmt.Errorf("failed to create stdout pipe: %v", err)
	}

	stderr, err := sshSession.StderrPipe()
	if err != nil {
		return ret, fmt.Errorf("failed to create stderr pipe: %v", err)
	}

	// The AMI has one kind binary per kind version, named kind0<minor> (see kubernetes.KindBinaryName); the cluster
	// was created by one of them.
	err = sshSession.Start(`kind=$(command -v kind || ls /usr/local/bin/kind0* | sort -V | tail -n 1) && "$kind" get kubeconfig --name "$("$kind" get clusters | head -n 1)"`)
	if err != nil {
		return ret, fmt.Errorf("failed to start remote command: %v", err)
	}

	var stdoutBuf bytes.Buffer

	var wg sync.WaitGroup
	wg.Add(2)
	errChannel := make(chan error, 2)

	go func() {
		if _, err := io.Copy(&stdoutBuf, stdout); err != nil {
			errChannel <- fmt.Errorf("failed to read stdout: %v", err)
		}
		wg.Done()
	}()

	go func() {
		if _, err := io.Copy(&out, stderr); err != nil {
			errChannel <- fmt.Errorf("failed to read stderr: %v", err)
		}
		wg.Done()
	}()

	err = sshSession.Wait()
	wg.Wait()
	close(errChannel)
	for err := range errChannel {
		if err != nil {
			return ret, err
		}
	}

	if err != nil {
		return ret, fmt.Errorf("remote command exited with error: %v", err)
	}

	kubeconfig, err := clientcmd.Load(stdoutBuf.Bytes())
	if err != nil {
		return ret, fmt.Errorf("failed to parse kubeconfig: %v", err)
	}

	for _, cluster := range kubeconfig.Clusters {
		cluster.Server = strings.Replace(cluster.Server, "0.0.0.0", *instanceIP, 1)
		cluster.CertificateAuthorityData = nil
		cluster.InsecureSkipTLSVerify = true
	}

	err = k8sutils.DumpK8sClusterState(ctx, kubeconfig, &out)
	if err != nil {
		return ret, fmt.Errorf("failed to dump cluster state: %v", err)
	}

	return ret, nil
}

// DumpKubeadmClusterState dumps the state of a kubeadm-on-VM cluster by reading
// the admin kubeconfig from the VM over SSH and dumping the cluster resources.
func DumpKubeadmClusterState(ctx context.Context, name string) (ret string, err error) {
	var out strings.Builder
	defer func() { ret = out.String() }()

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to load AWS config: %v", err)
	}
	ec2Client := awsec2.NewFromConfig(cfg)

	currentUser, _ := user.Current()
	instanceName := name + "-aws-kubeadm"
	instancesDescription, err := ec2Client.DescribeInstances(ctx, &awsec2.DescribeInstancesInput{
		Filters: []awsec2types.Filter{
			{Name: pointer.Ptr("tag:managed-by"), Values: []string{"pulumi"}},
			{Name: pointer.Ptr("tag:username"), Values: []string{currentUser.Username}},
			{Name: pointer.Ptr("tag:Name"), Values: []string{instanceName}},
		},
	})
	if err != nil {
		return ret, fmt.Errorf("failed to describe instances: %v", err)
	}
	if instancesDescription == nil || len(instancesDescription.Reservations) == 0 || len(instancesDescription.Reservations[0].Instances) != 1 {
		return ret, fmt.Errorf("did not find exactly one instance for %s", instanceName)
	}
	instanceIP := instancesDescription.Reservations[0].Instances[0].PrivateIpAddress
	if instanceIP == nil {
		return ret, errors.New("failed to get private IP of instance")
	}

	sshClient, err := sshutils.SshConnectToInstance(*instanceIP, "22", "ec2-user")
	if err != nil {
		return ret, fmt.Errorf("failed to dial SSH server %s: %v", *instanceIP, err)
	}
	defer sshClient.Close()

	sshSession, err := sshClient.NewSession()
	if err != nil {
		return ret, fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer sshSession.Close()

	stdout, err := sshSession.StdoutPipe()
	if err != nil {
		return ret, fmt.Errorf("failed to create stdout pipe: %v", err)
	}
	stderr, err := sshSession.StderrPipe()
	if err != nil {
		return ret, fmt.Errorf("failed to create stderr pipe: %v", err)
	}

	if err := sshSession.Start("sudo cat /etc/kubernetes/admin.conf"); err != nil {
		return ret, fmt.Errorf("failed to start remote command: %v", err)
	}

	var stdoutBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	errChannel := make(chan error, 2)
	go func() {
		if _, err := io.Copy(&stdoutBuf, stdout); err != nil {
			errChannel <- fmt.Errorf("failed to read stdout: %v", err)
		}
		wg.Done()
	}()
	go func() {
		if _, err := io.Copy(&out, stderr); err != nil {
			errChannel <- fmt.Errorf("failed to read stderr: %v", err)
		}
		wg.Done()
	}()
	waitErr := sshSession.Wait()
	wg.Wait()
	close(errChannel)
	for e := range errChannel {
		if e != nil {
			return ret, e
		}
	}
	if waitErr != nil {
		return ret, fmt.Errorf("remote command exited with error: %v", waitErr)
	}

	kubeconfig, err := clientcmd.Load(stdoutBuf.Bytes())
	if err != nil {
		return ret, fmt.Errorf("failed to parse kubeconfig: %v", err)
	}
	for _, cluster := range kubeconfig.Clusters {
		cluster.Server = "https://" + *instanceIP + ":6443"
		cluster.CertificateAuthorityData = nil
		cluster.InsecureSkipTLSVerify = true
	}

	if err := k8sutils.DumpK8sClusterState(ctx, kubeconfig, &out); err != nil {
		return ret, fmt.Errorf("failed to dump cluster state: %v", err)
	}
	return ret, nil
}
