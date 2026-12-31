// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package resolvers holds resolvers related files
package resolvers

import (
	"context"
	"fmt"
	"sort"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"

	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dns"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/inuse"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dentry"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/envvars"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/file"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/golabelsctx"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/hash"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/netns"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/otelattrs"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/securitycontext"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/selinux"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sign"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/syscallctx"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tc"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usergroup"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usersessions"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
)

// EBPFResolvers holds the list of the event attribute resolvers
type EBPFResolvers struct {
	manager                 *manager.Manager
	MountResolver           mount.ResolverInterface
	TimeResolver            *ktime.Resolver
	UserGroupResolver       *usergroup.Resolver
	TagsResolver            *tags.LinuxResolver
	DentryResolver          *dentry.Resolver
	ProcessResolver         *process.EBPFResolver
	NamespaceResolver       *netns.Resolver
	CGroupResolver          *cgroup.Resolver
	TCResolver              *tc.Resolver
	PathResolver            path.ResolverInterface
	SBOMResolver            *sbom.Resolver
	UsageRecorder           *inuse.Recorder
	SecurityContextResolver securitycontext.Resolver
	HashResolver            *hash.Resolver
	UserSessionsResolver    *usersessions.Resolver
	SyscallCtxResolver      *syscallctx.Resolver
	GoLabelsCtxResolver     *golabelsctx.Resolver
	OTelAttrsResolver       *otelattrs.Resolver
	DNSResolver             *dns.Resolver
	FileMetadataResolver    *file.Resolver
	SignatureResolver       *sign.Resolver

	SnapshotUsingListmount bool
}

// NewEBPFResolvers creates a new instance of EBPFResolvers
func NewEBPFResolvers(config *config.Config, manager *manager.Manager, statsdClient statsd.ClientInterface, scrubber *utils.Scrubber, eRPC *erpc.ERPC, opts Opts) (*EBPFResolvers, error) {
	dentryResolver, err := dentry.NewResolver(config.Probe, statsdClient, eRPC)
	if err != nil {
		return nil, err
	}

	timeResolver, err := ktime.NewResolver()
	if err != nil {
		return nil, err
	}

	tcResolver := tc.NewResolver(config.Probe)

	namespaceResolver, err := netns.NewResolver(config.Probe, manager, statsdClient, tcResolver)
	if err != nil {
		return nil, err
	}

	sbomResolver := newSBOMResolver(config.RuntimeSecurity, statsdClient, opts.WorkloadMeta)

	cgroupsResolver, err := cgroup.NewResolver(statsdClient, nil, dentryResolver)
	if err != nil {
		return nil, err
	}

	// A systemd service takes the version of the package of its unit file.
	var versionResolver func(servicePath string) string
	if sbomResolver != nil {
		versionResolver = sbomResolver.HostPackageVersion
	}

	tagsResolver := tags.NewResolver(config.RuntimeSecurity.TagsResolverQueueSize, opts.Tagger, cgroupsResolver, versionResolver)

	userGroupResolver, err := usergroup.NewResolver(cgroupsResolver)
	if err != nil {
		return nil, err
	}

	if sbomResolver != nil {
		if err := cgroupsResolver.RegisterListener(cgroup.CGroupDeleted, sbomResolver.OnCGroupDeletedEvent); err != nil {
			return nil, err
		}
		if err := tagsResolver.RegisterListener(tags.WorkloadSelectorResolved, sbomResolver.OnWorkloadSelectorResolvedEvent); err != nil {
			return nil, err
		}
	}

	if err := cgroupsResolver.RegisterListener(cgroup.CGroupDeleted, userGroupResolver.OnCGroupDeletedEvent); err != nil {
		return nil, err
	}

	var mountResolver mount.ResolverInterface

	var pathResolver path.ResolverInterface
	if opts.PathResolutionEnabled {
		// Force the use of redemption for now, as it seems that the kernel reference counter on mounts used to remove mounts is not working properly.
		// This means that we can remove mount entries that are still in use.
		resolverOpts := mount.ResolverOpts{
			UseProcFS:              true,
			SnapshotUsingListMount: config.Probe.SnapshotUsingListmount,
		}
		mountResolver, err = mount.NewResolver(statsdClient, dentryResolver, resolverOpts)
		if err != nil {
			return nil, err
		}
		pathResolver = path.NewResolver(dentryResolver, mountResolver)
	} else {
		mountResolver = &mount.NoOpResolver{}
		pathResolver = &path.NoOpResolver{}
	}

	usageRecorder, err := newUsageRecorder(config.RuntimeSecurity, statsdClient, containerImage(opts.WorkloadMeta, tagsResolver), mountResolver, cgroupsResolver)
	if err != nil {
		return nil, err
	}

	processOpts := process.NewResolverOpts()
	processOpts.WithEnvsValue(config.Probe.EnvsWithValue)
	if opts.TTYFallbackEnabled {
		processOpts.WithTTYFallbackEnabled()
	}
	if opts.EnvVarsResolutionEnabled {
		processOpts.WithEnvsResolutionEnabled()
	}

	var envVarsResolver *envvars.Resolver
	if opts.EnvVarsResolutionEnabled {
		envVarsResolver = envvars.NewEnvVarsResolver(config.Probe)
	}

	var dnsResolver *dns.Resolver
	if config.Probe.DNSResolutionEnabled {
		dnsResolver, err = dns.NewDNSResolver(config.Probe, statsdClient)
		if err != nil {
			return nil, err
		}
	}

	hashResolver, err := hash.NewResolver(config.RuntimeSecurity, statsdClient, cgroupsResolver)
	if err != nil {
		return nil, err
	}

	userSessionsResolver, err := usersessions.NewResolver(config.RuntimeSecurity.UserSessionsCacheSize, config.RuntimeSecurity.SSHUserSessionsEnabled)
	if err != nil {
		return nil, err
	}

	fileMetadataResolver, err := file.NewResolver(config.RuntimeSecurity, statsdClient, &file.Opt{CgroupResolver: cgroupsResolver})
	if err != nil {
		return nil, err
	}

	processResolver, err := process.NewEBPFResolver(manager, config.Probe, statsdClient,
		scrubber, mountResolver, cgroupsResolver, userGroupResolver, timeResolver, pathResolver, envVarsResolver, userSessionsResolver, processOpts)
	if err != nil {
		return nil, err
	}

	resolvers := &EBPFResolvers{
		manager:                 manager,
		MountResolver:           mountResolver,
		TimeResolver:            timeResolver,
		UserGroupResolver:       userGroupResolver,
		TagsResolver:            tagsResolver,
		DentryResolver:          dentryResolver,
		NamespaceResolver:       namespaceResolver,
		CGroupResolver:          cgroupsResolver,
		TCResolver:              tcResolver,
		ProcessResolver:         processResolver,
		PathResolver:            pathResolver,
		SBOMResolver:            sbomResolver,
		UsageRecorder:           usageRecorder,
		SecurityContextResolver: securitycontext.NewWorkloadmetaResolver(opts.WorkloadMeta),
		HashResolver:            hashResolver,
		UserSessionsResolver:    userSessionsResolver,
		SyscallCtxResolver:      syscallctx.NewResolver(),
		GoLabelsCtxResolver:     golabelsctx.NewResolver(),
		OTelAttrsResolver:       otelattrs.NewResolver(),
		DNSResolver:             dnsResolver,
		FileMetadataResolver:    fileMetadataResolver,
		SnapshotUsingListmount:  config.Probe.SnapshotUsingListmount,
		SignatureResolver:       sign.NewSignatureResolver(),
	}

	return resolvers, nil
}

// newSBOMResolver returns the SBOM resolver, or nil where it is off. It logs a
// resolver that fails to build, turns its settings off in cfg, and returns nil,
// so that the event monitor starts without it.
func newSBOMResolver(cfg *config.RuntimeSecurityConfig, statsdClient statsd.ClientInterface, wmeta workloadmeta.Component) *sbom.Resolver {
	if !cfg.SBOMResolverEnabled {
		return nil
	}
	r, err := sbom.NewSBOMResolver(cfg, statsdClient, wmeta)
	if err != nil {
		seclog.Warnf("Failed to create the SBOM resolver, turning it off: %v", err)
		cfg.SBOMResolverEnabled = false
		cfg.SBOMResolverHostEnabled = false
		return nil
	}
	return r
}

// newUsageRecorder returns the usage recorder, or nil where the runtime usage
// enrichment of SBOMs is off. The recorder asks mounts for the mount of each
// event of a host file, and drops the containers whose cgroups go away.
// newUsageRecorder logs a recorder that fails to build, turns the enrichment
// off in cfg, and returns nil, so that the event monitor starts without it.
func newUsageRecorder(cfg *config.RuntimeSecurityConfig, statsdClient statsd.ClientInterface, image func(id string) (string, bool), mounts inuse.MountResolver, cgroupsResolver *cgroup.Resolver) (*inuse.Recorder, error) {
	if !cfg.SBOMResolverUsageEnabled {
		return nil, nil
	}
	recorderConfig := inuse.DefaultConfig()
	recorderConfig.Host = cfg.SBOMUsageHostEnabled
	recorderConfig.ForwardInterval = cfg.SBOMResolverForwardInterval
	recorderConfig.RunGap = cfg.SBOMResolverEnrichmentInterval
	r, err := inuse.New(recorderConfig, statsdClient, image, mounts)
	if err != nil {
		seclog.Warnf("Failed to create the usage recorder, turning off the runtime usage enrichment of SBOMs: %v", err)
		cfg.SBOMResolverUsageEnabled = false
		cfg.SBOMUsageHostEnabled = false
		return nil, nil
	}
	// A container can hold several cgroups, and goes with the last one.
	remaining := func(id containerutils.ContainerID) bool {
		return cgroupsResolver.GetCacheEntryContainerID(id) != nil
	}
	if err := cgroupsResolver.RegisterListener(cgroup.CGroupDeleted, func(entry *cgroupModel.CacheEntry) {
		r.OnCGroupDeleted(entry, remaining)
	}); err != nil {
		return nil, err
	}
	return r, nil
}

// Start the resolvers
func (r *EBPFResolvers) Start(ctx context.Context) error {
	if err := r.ProcessResolver.Start(ctx); err != nil {
		return err
	}

	if err := r.TagsResolver.Start(ctx); err != nil {
		return err
	}

	if err := r.DentryResolver.Start(r.manager); err != nil {
		return err
	}

	if err := r.SyscallCtxResolver.Start(r.manager); err != nil {
		return err
	}

	if err := r.GoLabelsCtxResolver.Start(r.manager); err != nil {
		return err
	}

	if err := r.OTelAttrsResolver.Start(r.manager); err != nil {
		return err
	}

	r.CGroupResolver.Start(ctx)
	if r.SBOMResolver != nil {
		r.SBOMResolver.Start(ctx)
	}
	if r.UsageRecorder != nil {
		r.UsageRecorder.Start(ctx)
	}

	if err := r.UserSessionsResolver.Start(r.manager); err != nil {
		return err
	}
	return r.NamespaceResolver.Start(ctx)
}

// Snapshot collects data on the current state of the system to populate user space and kernel space caches.
func (r *EBPFResolvers) Snapshot() error {
	if err := r.snapshot(); err != nil {
		return fmt.Errorf("unable to snapshot processes: %w", err)
	}

	r.ProcessResolver.SetState(process.Snapshotted)

	selinuxStatusMap, err := managerhelper.Map(r.manager, "selinux_enforce_status")
	if err != nil {
		return fmt.Errorf("unable to snapshot SELinux: %w", err)
	}

	if err := selinux.SnapshotSELinux(selinuxStatusMap); err != nil {
		return err
	}

	return nil
}

// snapshot internal version of Snapshot. Calls the relevant resolvers to sync their caches.
func (r *EBPFResolvers) snapshot() error {
	// List all processes, to trigger the process and mount snapshots
	processes, err := utils.GetProcesses()
	if err != nil {
		return err
	}

	// make sure to insert them in the creation time order
	sort.Slice(processes, func(i, j int) bool {
		procA := processes[i]
		procB := processes[j]

		createA, err := procA.CreateTime()
		if err != nil {
			return processes[i].Pid < processes[j].Pid
		}

		createB, err := procB.CreateTime()
		if err != nil {
			return processes[i].Pid < processes[j].Pid
		}

		if createA == createB {
			return processes[i].Pid < processes[j].Pid
		}

		return createA < createB
	})

	err = r.MountResolver.SyncCache()

	if err != nil {
		seclog.Errorf("failed to sync cache from listmount: %v", err)
		r.SnapshotUsingListmount = false
	}

	// Sync the namespace cache
	r.NamespaceResolver.SyncCache()

	// One snapshot for the whole walk: it reuses the buffers and the interned
	// mapped-object paths of each process for the next, and is released with
	// the walk.
	otelProcCtx := r.ProcessResolver.NewOTelProcessContextSnapshot()

	for _, proc := range processes {
		// Sync the process cache
		r.ProcessResolver.SyncCache(proc)
		// If the process is running a Datadog tracer, populate the user-space
		// metadata and the kernel-side go_labels_procs map: the runtime
		// tracer_memfd_seal event that normally does it has already fired and
		// been missed for processes that started before the agent.
		r.ProcessResolver.SnapshotTracer(uint32(proc.Pid))
		// Likewise for the thread-context readers, which hang off the OTel
		// process context a process publishes rather than off its tracer
		// metadata, and whose publication was missed the same way.
		otelProcCtx.Resolve(uint32(proc.Pid))
	}

	return nil
}

// Close cleans up any underlying resolver that requires a cleanup
func (r *EBPFResolvers) Close() error {
	// clean up the handles in netns resolver
	r.NamespaceResolver.Close()

	// clean up the dentry resolver eRPC segment
	if err := r.DentryResolver.Close(); err != nil {
		fmt.Println(err)
		return err
	}
	// clean up the user sessions resolver goroutine and resources
	if r.UserSessionsResolver != nil {
		r.UserSessionsResolver.Close()
	}
	return nil
}

// containerImage returns the function that names the image of a container for
// the usage recorder: the image of the container in workloadmeta, else its
// image_id tag. A container whose tags resolve without an image is known
// without one.
func containerImage(wmeta workloadmeta.Component, tagsResolver *tags.LinuxResolver) func(string) (string, bool) {
	return func(id string) (string, bool) {
		if wmeta != nil {
			if ctr, err := wmeta.GetContainer(id); err == nil && ctr.Image.ID != "" {
				return ctr.Image.ID, true
			}
		}
		workloadTags, err := tagsResolver.ResolveWithErr(containerutils.ContainerID(id))
		if err != nil || len(workloadTags) == 0 {
			return "", false
		}
		return utils.GetTagValue("image_id", workloadTags), true
	}
}
