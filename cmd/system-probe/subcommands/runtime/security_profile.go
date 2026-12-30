// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package runtime

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/fx"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/DataDog/datadog-agent/cmd/system-probe/command"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secagent "github.com/DataDog/datadog-agent/pkg/security/agent"
	secconfig "github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage/backend"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
)

type securityProfileCliParams struct {
	*command.GlobalParams

	file                     string
	imageName                string
	imageTag                 string
	localStorageDirectory    string
	localStorageFormats      []string
	localStorageCompression  bool
	remoteStorageFormats     []string
	remoteStorageCompression bool
}

func securityProfileCommands(globalParams *command.GlobalParams) []*cobra.Command {
	securityProfileCmd := &cobra.Command{
		Use:   "security-profile",
		Short: "security profile commands",
	}

	securityProfileCmd.AddCommand(securityProfileShowCommands(globalParams)...)
	securityProfileCmd.AddCommand(listSecurityProfileCommands(globalParams)...)
	securityProfileCmd.AddCommand(saveSecurityProfileCommands(globalParams)...)
	securityProfileCmd.AddCommand(securityProfileGenerateCommands(globalParams)...)

	return []*cobra.Command{securityProfileCmd}
}

func securityProfileShowCommands(globalParams *command.GlobalParams) []*cobra.Command {
	cliParams := &securityProfileCliParams{
		GlobalParams: globalParams,
	}

	securityProfileShowCmd := &cobra.Command{
		Use:   "show",
		Short: "dump the content of a security-profile file",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(showSecurityProfile,
				fx.Supply(cliParams),
				fx.Supply(core.BundleParams{
					ConfigParams: config.NewAgentParams(globalParams.DatadogConfFilePath()),
					LogParams:    log.ForOneShot(command.LoggerName, "info", true)}),
				core.Bundle(),
			)
		},
	}

	securityProfileShowCmd.Flags().StringVar(
		&cliParams.file,
		"input",
		"",
		"path to the security-profile file",
	)

	return []*cobra.Command{securityProfileShowCmd}
}

func showSecurityProfile(_ log.Component, _ config.Component, _ secrets.Component, args *securityProfileCliParams) error {
	pp, err := profile.LoadProtoFromFile(args.file)
	if err != nil {
		return err
	}

	opts := protojson.MarshalOptions{
		EmitUnpopulated: true,
		UseProtoNames:   true,
		Indent:          "  ",
	}
	b, err := opts.Marshal(pp)
	if err != nil {
		return err
	}

	fmt.Println(string(b))

	return nil
}

func listSecurityProfileCommands(globalParams *command.GlobalParams) []*cobra.Command {
	cliParams := &securityProfileCliParams{
		GlobalParams: globalParams,
	}

	securityProfileListCmd := &cobra.Command{
		Use:   "list",
		Short: "get the list of active security profiles",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(listSecurityProfiles,
				fx.Supply(cliParams),
				fx.Supply(core.BundleParams{
					ConfigParams: config.NewAgentParams(globalParams.DatadogConfFilePath()),
					LogParams:    log.ForOneShot(command.LoggerName, "info", true)}),
				core.Bundle(),
				ipcfx.ModuleReadOnly(),
			)
		},
	}

	return []*cobra.Command{securityProfileListCmd}
}

func listSecurityProfiles(_ log.Component, _ config.Component, _ secrets.Component, ipc ipc.Component, _ *securityProfileCliParams) error {
	client, err := secagent.NewRuntimeSecurityCmdClient(ipc)
	if err != nil {
		return fmt.Errorf("unable to create a runtime security client instance: %w", err)
	}
	defer client.Close()

	output, err := client.ListSecurityProfiles()
	if err != nil {
		return fmt.Errorf("unable to send request to system-probe: %w", err)
	}
	if len(output.Error) > 0 {
		return fmt.Errorf("security profile list request failed: %s", output.Error)
	}

	if len(output.Profiles) > 0 {
		fmt.Println("security profiles:")
		for _, d := range output.Profiles {
			printSecurityProfileMessage(d)
		}
	} else {
		fmt.Println("no security profile found")
	}

	return nil
}

func printActivityTreeStats(prefix string, msg *api.ActivityTreeStatsMessage) {
	fmt.Printf("%s  activity_tree_stats:\n", prefix)
	fmt.Printf("%s    approximate_size: %v\n", prefix, msg.GetApproximateSize())
	fmt.Printf("%s    process_nodes_count: %v\n", prefix, msg.GetProcessNodesCount())
	fmt.Printf("%s    file_nodes_count: %v\n", prefix, msg.GetFileNodesCount())
	fmt.Printf("%s    dns_nodes_count: %v\n", prefix, msg.GetDNSNodesCount())
	fmt.Printf("%s    socket_nodes_count: %v\n", prefix, msg.GetSocketNodesCount())
	fmt.Printf("%s    capabilities_nodes_count: %v\n", prefix, msg.GetCapabilityNodesCount())
}

func printSecurityProfileMessage(msg *api.SecurityProfileMessage) {
	timeResolver, err := ktime.NewResolver()
	if err != nil {
		fmt.Printf("can't get new time resolver: %v\n", err)
		return
	}

	prefix := "  "
	fmt.Printf("%s## NAME: %s ##\n", prefix, msg.GetMetadata().GetName())
	fmt.Printf("%s  workload_selector:\n", prefix)
	fmt.Printf("%s    image_name: %v\n", prefix, msg.GetSelector().GetName())
	fmt.Printf("%s    image_tag: %v\n", prefix, msg.GetSelector().GetTag())
	fmt.Printf("%s  event_types: %v\n", prefix, msg.GetEventTypes())
	fmt.Printf("%s  global_state: %v\n", prefix, msg.GetProfileGlobalState())
	fmt.Printf("%s  Versions:\n", prefix)
	for imageTag, ctx := range msg.GetProfileContexts() {
		fmt.Printf("%s  - %s:\n", prefix, imageTag)
		fmt.Printf("%s    tags: %v\n", prefix, ctx.GetTags())
		// the first and last seen of a version are wall clock times, in nanoseconds since the epoch
		fmt.Printf("%s    first seen: %v\n", prefix, time.Unix(0, int64(ctx.GetFirstSeen())))
		fmt.Printf("%s    last seen: %v\n", prefix, time.Unix(0, int64(ctx.GetLastSeen())))
		for et, state := range ctx.GetEventTypeState() {
			fmt.Printf("%s    . %s: %s\n", prefix, et, state.GetEventProfileState())
			fmt.Printf("%s      last anomaly: %v\n", prefix, timeResolver.ResolveMonotonicTimestamp(state.GetLastAnomalyNano()))
		}
	}
	if len(msg.GetInstances()) > 0 {
		fmt.Printf("%s  instances:\n", prefix)
		for _, inst := range msg.GetInstances() {
			if inst.GetContainerID() != "" {
				fmt.Printf("%s    . container_id: %s\n", prefix, inst.GetContainerID())
			} else if inst.GetCGroupID() != "" {
				fmt.Printf("%s    . cgroup_id: %s\n", prefix, inst.GetCGroupID())
			} else {
				fmt.Printf("%s    . workload_id: (unknown)\n", prefix)
			}
			fmt.Printf("%s      tags: %v\n", prefix, inst.GetTags())
		}
	}
	printActivityTreeStats(prefix, msg.GetStats())
}

func saveSecurityProfileCommands(globalParams *command.GlobalParams) []*cobra.Command {
	cliParams := &securityProfileCliParams{
		GlobalParams: globalParams,
	}

	securityProfileSaveCmd := &cobra.Command{
		Use:   "save",
		Short: "saves the requested security profile to disk",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(saveSecurityProfile,
				fx.Supply(cliParams),
				fx.Supply(core.BundleParams{
					ConfigParams: config.NewAgentParams(globalParams.DatadogConfFilePath()),
					LogParams:    log.ForOneShot(command.LoggerName, "info", true)}),
				core.Bundle(),
				ipcfx.ModuleReadOnly(),
			)
		},
	}

	securityProfileSaveCmd.Flags().StringVar(
		&cliParams.imageName,
		"name",
		"",
		"image name of the workload selector used to lookup the profile",
	)
	_ = securityProfileSaveCmd.MarkFlagRequired("name")
	securityProfileSaveCmd.Flags().StringVar(
		&cliParams.imageTag,
		"tag",
		"",
		"image tag of the workload selector used to lookup the profile",
	)
	_ = securityProfileSaveCmd.MarkFlagRequired("tag")

	return []*cobra.Command{securityProfileSaveCmd}
}

func saveSecurityProfile(_ log.Component, _ config.Component, _ secrets.Component, ipc ipc.Component, args *securityProfileCliParams) error {
	client, err := secagent.NewRuntimeSecurityCmdClient(ipc)
	if err != nil {
		return fmt.Errorf("unable to create a runtime security client instance: %w", err)
	}
	defer client.Close()

	output, err := client.SaveSecurityProfile(args.imageName, args.imageTag)
	if err != nil {
		return fmt.Errorf("unable to send request to system-probe: %w", err)
	}
	if len(output.GetError()) > 0 {
		return fmt.Errorf("security profile save request failed: %s", output.Error)
	}

	if len(output.GetFile()) > 0 {
		fmt.Printf("security profile successfully saved at: %v\n", output.GetFile())
	} else {
		fmt.Println("security profile not found")
	}

	return nil
}

func securityProfileGenerateCommands(globalParams *command.GlobalParams) []*cobra.Command {
	generateCmd := &cobra.Command{
		Use:   "generate",
		Short: "generate command for security profiles",
	}

	generateCmd.AddCommand(securityProfileGenerateEncodingCommands(globalParams)...)

	return []*cobra.Command{generateCmd}
}

func securityProfileGenerateEncodingCommands(globalParams *command.GlobalParams) []*cobra.Command {
	cliParams := &securityProfileCliParams{
		GlobalParams: globalParams,
	}

	generateEncodingCmd := &cobra.Command{
		Use:   "encoding",
		Short: "encode a security profile to the requested formats",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(generateEncodingFromSecurityProfile,
				fx.Supply(cliParams),
				fx.Supply(core.BundleParams{
					ConfigParams: config.NewAgentParams(globalParams.DatadogConfFilePath()),
					LogParams:    log.ForOneShot(command.LoggerName, "info", true)}),
				core.Bundle(),
			)
		},
	}

	generateEncodingCmd.Flags().StringVar(
		&cliParams.file,
		"input",
		"",
		"path to the security profile file",
	)
	_ = generateEncodingCmd.MarkFlagRequired("input")
	generateEncodingCmd.Flags().StringVar(
		&cliParams.localStorageDirectory,
		"output",
		"/tmp/security_profiles/",
		"local storage output directory",
	)
	generateEncodingCmd.Flags().BoolVar(
		&cliParams.localStorageCompression,
		"compression",
		false,
		"defines if the local storage output should be compressed before persisting the data to disk",
	)
	generateEncodingCmd.Flags().StringArrayVar(
		&cliParams.localStorageFormats,
		"format",
		[]string{},
		fmt.Sprintf("local storage output formats. Available options are %v.", secconfig.AllStorageFormats()),
	)
	generateEncodingCmd.Flags().BoolVar(
		&cliParams.remoteStorageCompression,
		"remote-compression",
		true,
		"defines if the remote storage output should be compressed before sending the data",
	)
	generateEncodingCmd.Flags().StringArrayVar(
		&cliParams.remoteStorageFormats,
		"remote-format",
		[]string{},
		fmt.Sprintf("remote storage output formats. Available options are %v.", secconfig.AllStorageFormats()),
	)

	return []*cobra.Command{generateEncodingCmd}
}

func buildStorageRequests(args *securityProfileCliParams) ([]secconfig.StorageRequest, error) {
	localFormats, err := secconfig.ParseStorageFormats(args.localStorageFormats)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse local storage formats %v: %w", args.localStorageFormats, err)
	}

	remoteFormats, err := secconfig.ParseStorageFormats(args.remoteStorageFormats)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse remote storage formats %v: %w", args.remoteStorageFormats, err)
	}

	requests := make([]secconfig.StorageRequest, 0, len(localFormats)+len(remoteFormats))
	for _, format := range localFormats {
		requests = append(requests, secconfig.NewStorageRequest(
			secconfig.LocalStorage,
			format,
			args.localStorageCompression,
			args.localStorageDirectory,
		))
	}
	for _, format := range remoteFormats {
		requests = append(requests, secconfig.NewStorageRequest(
			secconfig.RemoteStorage,
			format,
			args.remoteStorageCompression,
			"",
		))
	}

	return requests, nil
}

func generateEncodingFromSecurityProfile(_ log.Component, _ config.Component, _ secrets.Component, args *securityProfileCliParams) error {
	// encoding request will be handled locally
	p := profile.New()

	// open and parse input file
	if err := p.Decode(args.file); err != nil {
		return err
	}

	storageRequests, err := buildStorageRequests(args)
	if err != nil {
		return fmt.Errorf("couldn't parse transcoding request for [%s]: %w", p.GetSelectorStr(), err)
	}

	persisted := make([]secconfig.StorageRequest, 0, len(storageRequests))

	var remoteStorage storage.SecurityProfileStorage
	for _, storageRequest := range storageRequests {
		switch storageRequest.Type {
		case secconfig.LocalStorage:
			data, err := p.Encode(storageRequest.Format)
			if err != nil {
				return fmt.Errorf("couldn't encode security profile: %w", err)
			}
			if err := writeEncodedProfileFile(storageRequest, p.Metadata.Name, data); err != nil {
				return fmt.Errorf("couldn't persist profile from %s to local storage: %w", args.file, err)
			}
			persisted = append(persisted, storageRequest)
		case secconfig.RemoteStorage:
			if remoteStorage == nil {
				remoteBackend, err := backend.NewActivityDumpRemoteBackend()
				if err != nil {
					return fmt.Errorf("couldn't instantiate remote storage backend: %w", err)
				}

				remoteStorage, err = storage.NewActivityDumpRemoteStorageForwarder(remoteBackend)
				if err != nil {
					return fmt.Errorf("couldn't instantiate remote storage: %w", err)
				}
			}
			data, err := p.Encode(storageRequest.Format)
			if err != nil {
				return fmt.Errorf("couldn't encode security profile: %w", err)
			}
			if err := remoteStorage.Persist(storageRequest, p, data); err != nil {
				return fmt.Errorf("couldn't persist profile from %s to remote storage: %w", args.file, err)
			}
			persisted = append(persisted, storageRequest)
		}
	}

	if len(persisted) > 0 {
		fmt.Printf("encoding generation succeeded:\n")
		for _, req := range persisted {
			printStorageRequest("\t", req, p.Metadata.Name)
		}
	} else {
		fmt.Println("encoding generation succeeded: empty output")
	}
	return nil
}

func writeEncodedProfileFile(req secconfig.StorageRequest, name string, data *bytes.Buffer) error {
	if err := storage.ValidateProfileName(name); err != nil {
		return err
	}
	if err := os.MkdirAll(req.OutputDirectory, 0o750); err != nil {
		return fmt.Errorf("couldn't create output directory [%s]: %w", req.OutputDirectory, err)
	}

	payload := data.Bytes()
	if req.Compression {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Name = fmt.Sprintf("%s.%s", name, req.Format.String())
		if _, err := zw.Write(payload); err != nil {
			_ = zw.Close()
			return fmt.Errorf("couldn't compress encoded profile: %w", err)
		}
		if err := zw.Close(); err != nil {
			return fmt.Errorf("couldn't finalize gzip output: %w", err)
		}
		payload = buf.Bytes()
	}

	outPath := req.GetOutputPath(name)
	tmpFile, err := os.CreateTemp(req.OutputDirectory, ".encode-*.tmp")
	if err != nil {
		return fmt.Errorf("couldn't create temporary file in [%s]: %w", req.OutputDirectory, err)
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("couldn't set permissions for [%s]: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("couldn't write encoded profile to [%s]: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("couldn't close [%s]: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return fmt.Errorf("couldn't rename [%s] to [%s]: %w", tmpPath, outPath, err)
	}
	success = true
	return nil
}

func printStorageRequest(prefix string, req secconfig.StorageRequest, name string) {
	fmt.Printf("%s- file: %s\n", prefix, req.GetOutputPath(name))
	fmt.Printf("%s  format: %s\n", prefix, req.Format.String())
	fmt.Printf("%s  storage type: %s\n", prefix, req.Type.String())
	fmt.Printf("%s  compression: %v\n", prefix, req.Compression)
}
