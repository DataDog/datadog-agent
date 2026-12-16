// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubernetes

import (
	"fmt"
	"net"
	"net/url"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/command"
	oscomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
)

const crcVersion = "2.58.0"

// OpenShiftKubeconfigForVM patches the kubeconfig CRC writes on a VM so that it can be used from
// outside the VM: its API servers become the forwarding of the API server on the IP of the VM, and
// their certificates are not verified.
func OpenShiftKubeconfigForVM(kubeconfig *clientcmdapi.Config, vmIP string) error {
	for name, cluster := range kubeconfig.Clusters {
		serverURL, err := url.Parse(cluster.Server)
		if err != nil {
			return fmt.Errorf("failed to parse the API server URL of cluster %s: %w", name, err)
		}
		serverURL.Host = net.JoinHostPort(vmIP, "8443")
		cluster.Server = serverURL.String()
		cluster.CertificateAuthority = ""
		cluster.CertificateAuthorityData = nil
		cluster.InsecureSkipTLSVerify = true
	}
	return nil
}

// OpenShiftClusterArgs holds the configuration parameters for a CRC-based OpenShift cluster.
type OpenShiftClusterArgs struct {
	PullSecretPath string
	CPUs           string
	Memory         string
	Disk           string
}

func NewLocalOpenShiftCluster(env config.Env, name string, args OpenShiftClusterArgs, pulumiResourceOptions ...pulumi.ResourceOption) (*Cluster, error) {
	return components.NewComponent(env, name, func(clusterComp *Cluster) error {
		openShiftClusterName := env.CommonNamer().DisplayName(49)
		pulumiResourceOptions = utils.MergeOptions[pulumi.ResourceOption](pulumiResourceOptions, pulumi.Parent(clusterComp))
		commonEnvironment := env
		runner := command.NewLocalRunner(env, command.LocalRunnerArgs{
			OSCommand: command.NewUnixOSCommand(),
		})

		crcSetup, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("crc-setup"), &command.Args{
			Create: pulumi.Sprintf("crc config set cpus %s && crc config set memory %s && crc config set disk-size %s && crc setup", args.CPUs, args.Memory, args.Disk),
			Delete: pulumi.String("crc cleanup"),
		}, pulumiResourceOptions...)
		if err != nil {
			return err
		}
		// Run crc start in a new session (setsid) so that vfkit — the hypervisor
		// child process — ends up in a different process group. The pulumi-command
		// provider uses Setpgid + CommandKiller to kill the entire process group on
		// cleanup; without setsid, vfkit gets SIGTERM'd when pulumi exits.
		startCluster, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("crc-start"), &command.Args{
			Create: pulumi.Sprintf(`python3 -c "import os,subprocess,sys; os.setsid(); sys.exit(subprocess.call(sys.argv[1:]))" crc start -p %s`, args.PullSecretPath),
			Delete: pulumi.String("(crc stop || true) && (crc delete -f || true)"),
			Triggers: pulumi.Array{
				pulumi.String(args.PullSecretPath),
				pulumi.String(args.CPUs),
				pulumi.String(args.Memory),
				pulumi.String(args.Disk),
			},
		}, utils.MergeOptions(pulumiResourceOptions, utils.PulumiDependsOn(crcSetup), pulumi.DeleteBeforeReplace(true))...)
		if err != nil {
			return err
		}

		kubeConfigCmd, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("get-kubeconfig"), &command.Args{
			Create: pulumi.String("cat ~/.crc/machines/crc/kubeconfig"),
		}, utils.MergeOptions(pulumiResourceOptions, utils.PulumiDependsOn(startCluster))...)
		if err != nil {
			return err
		}

		clusterComp.KubeConfig = kubeConfigCmd.StdoutOutput()
		clusterComp.ClusterName = openShiftClusterName.ToStringOutput()
		return nil
	}, pulumiResourceOptions...)
}

func NewOpenShiftCluster(env config.Env, vm *remote.Host, name string, args OpenShiftClusterArgs, opts ...pulumi.ResourceOption) (*Cluster, error) {
	return components.NewComponent(env, name, func(clusterComp *Cluster) error {
		openShiftClusterName := env.CommonNamer().DisplayName(49)
		opts = utils.MergeOptions[pulumi.ResourceOption](opts, pulumi.Parent(clusterComp))
		runner := vm.OS.Runner()
		commonEnvironment := env

		openShiftInstallBinary, err := InstallOpenShiftBinary(env, vm, opts...)
		if err != nil {
			return err
		}

		pullSecretContent, err := utils.ReadSecretFile(args.PullSecretPath)
		if err != nil {
			return err
		}
		pullSecretFile, err := vm.OS.FileManager().CopyInlineFile(
			pullSecretContent,
			"/tmp/pull-secret.txt",
		)
		if err != nil {
			return err
		}

		installLibvirt, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("install-libvirt"), &command.Args{
			Create: pulumi.String(`
		rpm -q libvirt NetworkManager || sudo dnf install -y libvirt NetworkManager`),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(openShiftInstallBinary))...)
		if err != nil {
			return err
		}
		// To avoid the crc-daemon.service being stopped when the user session ends, we enable linger for the user
		enableLinger, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("enable-linger"), &command.Args{
			Create: pulumi.String("loginctl enable-linger"),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(installLibvirt))...)
		if err != nil {
			return err
		}

		setupCRC, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("crc-setup"), &command.Args{
			Create: pulumi.Sprintf("crc setup --check-only || crc config set cpus %s && crc config set memory %s && crc config set disk-size %s && crc setup", args.CPUs, args.Memory, args.Disk),
			Delete: pulumi.String("crc cleanup"),
			Triggers: pulumi.Array{
				pulumi.String(args.CPUs),
				pulumi.String(args.Memory),
				pulumi.String(args.Disk),
			},
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(pullSecretFile, enableLinger))...)
		if err != nil {
			return err
		}

		startCRC, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("crc-start"), &command.Args{
			Create: pulumi.String(`crc start -p /tmp/pull-secret.txt`),
			Delete: pulumi.String("(crc stop || true) && (crc delete -f || true)"),
			Triggers: pulumi.Array{
				pulumi.String(args.PullSecretPath),
				pulumi.String(args.CPUs),
				pulumi.String(args.Memory),
				pulumi.String(args.Disk),
			},
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(setupCRC), pulumi.DeleteBeforeReplace(true))...)
		if err != nil {
			return err
		}
		socatInstall, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("install-socat"), &command.Args{
			Create: pulumi.String("sudo dnf install -y socat"),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(startCRC))...)
		if err != nil {
			return err
		}

		socatForwarding, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("socat-kubeapi-proxy"), &command.Args{
			Create: pulumi.String(`
                sudo nohup socat TCP-LISTEN:8443,bind=0.0.0.0,fork TCP:127.0.0.1:6443 > /tmp/socat.log 2>&1 &
            `),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(socatInstall))...)
		if err != nil {
			return err
		}

		kubeConfig, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("get-kubeconfig"), &command.Args{
			Create: pulumi.String("cat ~/.crc/machines/crc/kubeconfig"),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(socatForwarding))...)
		if err != nil {
			return err
		}

		// Wait for the cluster to be stable before proceeding. crc start gives up waiting for the
		// cluster operators after 10 minutes, with a mere warning, and a cluster whose operators are
		// still progressing can restart its API servers under the tests.
		// crc reports OpenShift as Running once no cluster operator is progressing or degraded.
		// Require it, all nodes to be Ready, and the API server to answer through the socat
		// forwarding that the tests use, for 6 checks in a row, 10 seconds apart. Give up after about
		// 20 minutes.
		waitControlPlane, err := runner.Command(commonEnvironment.CommonNamer().ResourceName("wait-control-plane-ready"), &command.Args{
			Create: pulumi.String(`
ocEnv=$(crc oc-env) || exit 1
eval "$ocEnv"
export KUBECONFIG=~/.crc/machines/crc/kubeconfig
stable=0
deadline=$((SECONDS + 1200))
while [ "$SECONDS" -lt "$deadline" ]; do
  if timeout 60 crc status -o json 2>/dev/null | grep -q '"openshiftStatus": *"Running"' &&
    timeout 60 oc get nodes --no-headers 2>/dev/null | awk '$2 != "Ready" { notReady = 1 } END { exit notReady || NR == 0 }' &&
    curl -fsk --max-time 10 https://127.0.0.1:8443/readyz | grep -qx ok; then
    stable=$((stable + 1))
    if [ "$stable" -ge 6 ]; then
      echo "Cluster is stable"
      exit 0
    fi
  else
    stable=0
  fi
  sleep 10
done

echo "Cluster is not stable after 20 minutes" >&2
timeout 60 crc status >&2
timeout 60 oc get nodes,clusteroperators >&2
curl -sSk --max-time 10 https://127.0.0.1:8443/readyz >&2
exit 1
`),
		}, utils.MergeOptions(opts, utils.PulumiDependsOn(kubeConfig))...)
		if err != nil {
			return err
		}

		clusterComp.KubeConfig = pulumi.All(kubeConfig.StdoutOutput(), vm.Address, waitControlPlane.StdoutOutput()).ApplyT(func(args []interface{}) (string, error) {
			// args[2] is the output from waitControlPlane, ensuring it completes first
			kubeconfig, err := clientcmd.Load([]byte(args[0].(string)))
			if err != nil {
				return "", fmt.Errorf("failed to load the kubeconfig of CRC: %w", err)
			}
			if err := OpenShiftKubeconfigForVM(kubeconfig, args[1].(string)); err != nil {
				return "", err
			}
			patched, err := clientcmd.Write(*kubeconfig)
			return string(patched), err
		}).(pulumi.StringOutput)
		clusterComp.ClusterName = openShiftClusterName.ToStringOutput()
		return nil
	}, opts...)
}

func InstallOpenShiftBinary(env config.Env, vm *remote.Host, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	openShiftArch := vm.OS.Descriptor().Architecture
	if openShiftArch == oscomp.AMD64Arch {
		openShiftArch = "amd64"
	}
	return vm.OS.Runner().Command(
		env.CommonNamer().ResourceName("crc-install"),
		&command.Args{
			Triggers: pulumi.Array{
				pulumi.String(crcVersion),
			},
			Create: pulumi.Sprintf(`crc version || curl --fail -sL https://mirror.openshift.com/pub/openshift-v4/clients/crc/%s/crc-linux-%s.tar.xz | \
	sudo tar -xJ -C /usr/local/bin --strip-components=1 crc-linux-%s-%s/crc`, crcVersion, openShiftArch, crcVersion, openShiftArch),
		}, opts...)
}
