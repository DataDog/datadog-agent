// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package client

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	kubeClient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	kubectlexec "k8s.io/kubectl/pkg/cmd/exec"
)

// KubernetesClient is a wrapper around the k8s client library and provides convenience methods for interacting with a
// k8s cluster
type KubernetesClient struct {
	K8sConfig *rest.Config
	K8sClient kubeClient.Interface
}

// NewKubernetesClient creates a new KubernetesClient
func NewKubernetesClient(config *rest.Config) (*KubernetesClient, error) {
	// Create client
	k8sClient, err := kubeClient.NewForConfig(config)
	if err != nil {
		return nil, err
	}

	return &KubernetesClient{
		K8sConfig: config,
		K8sClient: k8sClient,
	}, nil
}

// PodExecOption is a function that can be used to modify the PodExecOptions
type PodExecOption func(*corev1.PodExecOptions)

// PodExec execs into a given namespace/pod and returns the output for the given command
func (k *KubernetesClient) PodExec(namespace, pod, container string, cmd []string, podOptions ...PodExecOption) (stdout, stderr string, err error) {
	return k.PodExecWithContext(context.Background(), namespace, pod, container, cmd, podOptions...)
}

// PodExecWithContext is like PodExec, but stops streaming the command output when ctx is done.
// As with kubectl, the connection upgrade before the stream starts is only bounded by a ctx deadline, not by its
// cancellation. The command itself may keep running in the container.
func (k *KubernetesClient) PodExecWithContext(ctx context.Context, namespace, pod, container string, cmd []string, podOptions ...PodExecOption) (stdout, stderr string, err error) {
	req := k.K8sClient.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec")
	option := &corev1.PodExecOptions{
		Stdin:     false,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
		Container: container,
		Command:   cmd,
	}

	for _, podOption := range podOptions {
		podOption(option)
	}

	req.VersionedParams(
		option,
		scheme.ParameterCodec,
	)

	// Stream over WebSocket, falling back to SPDY when the API server doesn't support it, as kubectl does
	var stdoutSb, stderrSb strings.Builder
	err = (&kubectlexec.DefaultRemoteExecutor{}).ExecuteWithContext(ctx, req.URL(), k.K8sConfig, nil, &stdoutSb, &stderrSb, false, nil)
	if err != nil && ctx.Err() != nil {
		// The stream may still be writing to the buffers
		return "", "", err
	}

	return stdoutSb.String(), suppressGoCoverWarning(stderrSb.String()), err
}

// DownloadFromPod downloads a file or folder from a pod to a local destination
func (k *KubernetesClient) DownloadFromPod(namespace, podName, container, srcPath, destPath string) error {
	reader, outStream := io.Pipe()
	// Tar from the parent directory to avoid embedding parent folders (e.g., /tmp)

	parentDir := filepath.Dir(srcPath)
	baseName := filepath.Base(srcPath)
	options := &corev1.PodExecOptions{
		Container: container,
		// Use options first to satisfy both GNU tar and BusyBox tar
		Command: []string{"tar", "cf", "-", "-C", parentDir, baseName},
		Stdin:   false,
		Stdout:  true,
		Stderr:  true,
		TTY:     false,
	}

	req := k.K8sClient.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	req.VersionedParams(options, scheme.ParameterCodec)

	// Capture stream errors from the goroutine
	streamErrCh := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	go func() {
		var stderrSb strings.Builder

		streamErr := (&kubectlexec.DefaultRemoteExecutor{}).ExecuteWithContext(ctx, req.URL(), k.K8sConfig, nil, outStream, &stderrSb, false, nil)
		if streamErr != nil && !errors.Is(streamErr, context.Canceled) {
			stderr := ""
			if ctx.Err() == nil {
				// When ctx is done, the stream may still be writing to stderrSb
				stderr = stderrSb.String()
			}
			_ = outStream.CloseWithError(fmt.Errorf("stream error: %w, %s", streamErr, stderr))
			streamErrCh <- streamErr
			return
		}
		_ = outStream.Close()
		streamErrCh <- nil
	}()

	if err := os.MkdirAll(destPath, 0755); err != nil {
		return err
	}

	if err := extractTar(reader, baseName, destPath); err != nil {
		cancel()
		return err
	}
	// Reading the tar is complete; cancel the exec stream so it doesn't hang.
	cancel()

	// Ensure the exec stream completed successfully
	streamErr := <-streamErrCh

	return streamErr
}

// extractTar reads a tar stream produced by `tar cf - -C <parent> <baseName>`
// and writes its contents into destPath. When baseName is a directory the
// top-level directory entry is stripped so children land directly in destPath.
// When baseName is a single file it is written into destPath as-is.
func extractTar(r io.Reader, baseName, destPath string) error {
	tarReader := tar.NewReader(r)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		entryName := strings.TrimPrefix(header.Name, "./")

		// When downloading a directory, skip the top-level directory entry and
		// strip its prefix from children so contents land directly in destPath.
		// Only skip directory entries here; a single file whose name equals
		// baseName must be kept, otherwise single-file downloads produce nothing.
		if (entryName == baseName || entryName == baseName+"/") && header.Typeflag == tar.TypeDir {
			continue
		}
		if after, ok := strings.CutPrefix(entryName, baseName+"/"); ok {
			entryName = after
		}
		target := filepath.Join(destPath, entryName)

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			dir := filepath.Dir(target)
			if err := os.MkdirAll(dir, 0755); err != nil {
				return err
			}

			file, err := os.Create(target)
			if err != nil {
				return err
			}
			if _, err := io.Copy(file, tarReader); err != nil {
				_ = file.Close()
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}
