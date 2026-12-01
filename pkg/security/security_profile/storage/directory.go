// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package storage holds files related to storages for security profiles
package storage

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

const directoryPerm = fs.FileMode(0750)

type profileEntry struct {
	selector   cgroupModel.WorkloadSelector
	shortImage string
	filePaths  []string // a same profile can be stored using multiple file formats
}

// Directory is a local storage for security profiles
type Directory struct {
	// Directory where the security profiles are stored
	directoryPath string
	// Maximum number of security profiles to keep
	maxProfiles int

	profilesLock sync.RWMutex
	// profiles is a LRU cache that keeps track of profiles stored by the directory. Profiles are indexed by their name.
	profiles *simplelru.LRU[string, *profileEntry]

	// deleteReason is the reason of the next deletion of a profile: max_profiles for the LRU, unless a caller removes
	// an entry itself. Read and written under the write lock of profilesLock.
	deleteReason string
	// deleted counts the deleted profiles per workload and reason since the last telemetry, under the write lock of
	// profilesLock
	deleted map[deletedProfileKey]uint64
}

// the reasons a profile is deleted from the local storage
const (
	// deleteReasonMaxProfiles: the LRU evicted the profile, the directory holding its maximum number of profiles
	deleteReasonMaxProfiles = "max_profiles"
	// deleteReasonIncompatibleFormat: the profile was loaded and didn't match the current format
	deleteReasonIncompatibleFormat = "incompatible_format"
)

// deletedProfileKey is the workload and the reason of the deleted profiles of the local storage
type deletedProfileKey struct {
	selector   cgroupModel.WorkloadSelector
	shortImage string
	reason     string
}

// onEvict removes the files of an entry leaving the LRU, and counts it. It is called with the write lock of
// profilesLock held.
func (d *Directory) onEvict(name string, entry *profileEntry) {
	for _, filePath := range entry.filePaths {
		if err := os.Remove(filePath); err != nil {
			seclog.Errorf("failed to remove file [%s] for profile %s: %v", filePath, name, err)
		}
	}
	d.deleted[deletedProfileKey{selector: entry.selector, shortImage: entry.shortImage, reason: d.deleteReason}]++
}

func createDir(dir string) error {
	if err := os.MkdirAll(dir, directoryPerm); err != nil && !os.IsExist(err) {
		return fmt.Errorf("couldn't create directory [%s]: %w", dir, err)
	}
	return nil
}

func fileHasProfileExtension(path string) bool {
	format, err := config.ParseStorageFormat(filepath.Ext(path))
	return err == nil && format == config.Profile
}

func fileHasStorageExtension(path string) bool {
	name := strings.TrimSuffix(filepath.Base(path), ".gz")
	_, err := config.ParseStorageFormat(filepath.Ext(name))
	return err == nil
}

// ClearLocalProfilesOnStart deletes every locally stored security profile in directoryPath. Unlike
// a persisted marker it clears on every start, which is the behavior wanted for tests.
func ClearLocalProfilesOnStart(directoryPath string) error {
	entries, err := os.ReadDir(directoryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("couldn't list files in [%s]: %w", directoryPath, err)
	}

	for _, entry := range entries {
		if entry.IsDir() || !fileHasStorageExtension(entry.Name()) {
			continue
		}
		path := filepath.Join(directoryPath, entry.Name())
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("couldn't delete local security profile [%s]: %w", path, err)
		}
		seclog.Infof("deleted local security profile [%s]", path)
	}

	return nil
}

// ValidateProfileName checks that a profile name can safely be used as a filename inside the
// storage directory. The name can come from an untrusted source (e.g. the metadata of an activity
// dump provided to the transcoding API), so it must not be able to escape the directory.
func ValidateProfileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid profile name %q", name)
	}
	return nil
}

// profileNameFromFile returns the profile name encoded in a storage filename. Persist writes
// files as "<name>.<format>" (with an optional ".gz" suffix), so the name is the filename with
// those extensions stripped. Used to attribute an on-disk file back to its profile selector.
func profileNameFromFile(filename string) string {
	filename = strings.TrimSuffix(filename, ".gz")
	return strings.TrimSuffix(filename, filepath.Ext(filename))
}

// ErrUnresolvedWorkloadSelector is returned when a profile has no container or cgroup ID, or lacks the matching image_name or service tag
var ErrUnresolvedWorkloadSelector = errors.New("workload selector not resolved")

type profileFile struct {
	path  string
	mTime time.Time
}

// NewDirectory creates a new Directory instance, loading the existing profiles from the provided directory path
func NewDirectory(directoryPath string, maxProfiles int) (*Directory, error) {
	d := &Directory{
		directoryPath: directoryPath,
		maxProfiles:   maxProfiles,
		deleteReason:  deleteReasonMaxProfiles,
		deleted:       make(map[deletedProfileKey]uint64),
	}
	profiles, err := simplelru.NewLRU[string, *profileEntry](maxProfiles, d.onEvict)
	if err != nil {
		return nil, fmt.Errorf("failed to create LRU cache: %w", err)
	}

	files, err := os.ReadDir(directoryPath)
	if err != nil {
		if os.IsNotExist(err) {
			files = nil
			if err := createDir(directoryPath); err != nil {
				return nil, err
			}
		} else {
			return nil, fmt.Errorf("couldn't list files in the provided directory: %w", err)
		}
	}

	var fileSlice []*profileFile
	for _, file := range files {
		if !fileHasProfileExtension(file.Name()) {
			continue
		}

		fileInfo, err := file.Info()
		if err != nil {
			seclog.Warnf("failed to retrieve file [%s] information: %s", file.Name(), err)
			continue
		}

		if !fileInfo.Mode().IsRegular() {
			continue
		}

		fileSlice = append(fileSlice, &profileFile{
			path:  filepath.Join(directoryPath, file.Name()),
			mTime: fileInfo.ModTime(),
		})
	}

	// sort from oldest to newest
	slices.SortFunc(fileSlice, func(a, b *profileFile) int {
		if a.mTime.Equal(b.mTime) {
			return 0
		} else if a.mTime.Before(b.mTime) {
			return -1
		}
		return 1
	})

	for _, file := range fileSlice {
		pProto, err := profile.LoadProtoFromFile(file.path)
		if err != nil {
			seclog.Warnf("failed to load profile from file [%s]: %s", file.path, err)
			if errors.Is(err, profile.ErrDecodeProtobufProfile) {
				_ = os.Remove(file.path)
			}
			continue
		}
		if pProto.Metadata == nil {
			seclog.Warnf("profile loaded from file [%s] has no metadata", file.path)
			_ = os.Remove(file.path)
			continue
		}
		if pProto.Selector == nil {
			seclog.Warnf("profile loaded from file [%s] has no selector", file.path)
			_ = os.Remove(file.path)
			continue
		}

		selector := cgroupModel.ProtoToWorkloadSelector(pProto.Selector)
		selector.IsCGroup = profile.IsCGroupProto(pProto)
		profiles.Add(pProto.Metadata.Name, &profileEntry{
			selector:   selector,
			shortImage: profile.ShortImageFromProto(pProto),
			filePaths:  []string{file.path},
		})
	}

	d.profiles = profiles
	return d, nil
}

// Persist persists the provided profile to the directory
func (d *Directory) Persist(request config.StorageRequest, p *profile.Profile, raw *bytes.Buffer) error {
	if err := ValidateProfileName(p.Metadata.Name); err != nil {
		return err
	}
	selector := p.GetWorkloadSelector()
	if selector == nil {
		return ErrUnresolvedWorkloadSelector
	}

	filename := fmt.Sprintf("%s.%s", p.Metadata.Name, request.Format.String())

	if request.Compression {
		compressedData, err := compressWithGZip(filename, raw.Bytes())
		if err != nil {
			return err
		}
		raw = compressedData
		filename += ".gz"
	}

	filePath := filepath.Join(d.directoryPath, filename)

	tmpFilePath := filePath + ".tmp"

	if err := createDir(d.directoryPath); err != nil {
		return err
	}

	file, err := os.Create(tmpFilePath)
	if err != nil {
		return fmt.Errorf("couldn't persist to file [%s]: %w", tmpFilePath, err)
	}
	defer file.Close()

	// set output file access mode
	if err := file.Chmod(0400); err != nil {
		return fmt.Errorf("couldn't set mod for file [%s]: %w", file.Name(), err)
	}

	// persist data to disk
	if _, err := file.Write(raw.Bytes()); err != nil {
		return fmt.Errorf("couldn't write to file [%s]: %w", file.Name(), err)
	}

	if err := file.Close(); err != nil {
		return fmt.Errorf("could not close file [%s]: %w", file.Name(), err)
	}

	if err := os.Rename(tmpFilePath, filePath); err != nil {
		return fmt.Errorf("couldn't rename file from [%s] to [%s]: %w", tmpFilePath, filePath, err)
	}

	seclog.Infof("[%s] file for [%s] written at: [%s]", request.Format, p.GetSelectorStr(), filePath)

	shortImage := p.ShortImage()

	d.profilesLock.Lock()
	entry, ok := d.profiles.Get(p.Metadata.Name)
	if ok && !slices.Contains(entry.filePaths, filePath) { // the file can already exist if the profile was updated
		entry.filePaths = append(entry.filePaths, filePath)
	} else if !ok {
		d.profiles.Add(p.Metadata.Name, &profileEntry{
			selector:   *selector,
			shortImage: shortImage,
			filePaths:  []string{filePath},
		})
	}
	if ok && shortImage != "" {
		entry.shortImage = shortImage
	}
	d.profilesLock.Unlock()

	return nil
}

// Load loads the profile for the provided selector if it exists. A profile file of an older format is removed from
// the disk and from the directory, and the next matching profile, if any, is tried: the profile is learned again,
// and the new file replaces the old one.
func (d *Directory) Load(wls *cgroupModel.WorkloadSelector, p *profile.Profile) (bool, error) {
	if wls == nil {
		return false, errors.New("no selector was provided")
	}

	if p == nil {
		return false, errors.New("no profile was provided")
	}

	// write lock: a profile of an older format is removed
	d.profilesLock.Lock()
	defer d.profilesLock.Unlock()

	for _, name := range d.profiles.Keys() {
		entry, ok := d.profiles.Peek(name)
		if !ok || !entry.selector.Match(*wls) {
			continue
		}
		loaded, err := loadEntry(entry, p)
		if errors.Is(err, profile.ErrIncompatibleProfile) {
			// the validation runs before the decoding, so p is left untouched
			seclog.Infof("removing the profile %s of the local storage, it is of an older format and is learned again: %v", name, err)
			d.deleteReason = deleteReasonIncompatibleFormat
			d.profiles.Remove(name)
			d.deleteReason = deleteReasonMaxProfiles
			continue
		}
		if err != nil {
			return false, err
		}
		if loaded {
			return true, nil
		}
	}

	return false, nil
}

// loadEntry decodes the first profile file of entry into p
func loadEntry(entry *profileEntry, p *profile.Profile) (bool, error) {
	for _, file := range entry.filePaths {
		if !fileHasProfileExtension(file) {
			continue
		}
		if err := p.Decode(file); err != nil {
			return false, fmt.Errorf("failed to decode profile [%s]: %w", file, err)
		}
		return true, nil
	}
	return false, nil
}

// SizesBySelector returns the on-disk size in bytes used by each stored profile, keyed by
// workload selector. It walks the directory and attributes every storage-format file to the
// selector of the profile it belongs to (matched by file name), so all persisted formats of a
// profile (e.g. .profile + .json) are summed together.
func (d *Directory) SizesBySelector() map[cgroupModel.WorkloadSelector]int64 {
	d.profilesLock.RLock()
	selectorByName := make(map[string]cgroupModel.WorkloadSelector, d.profiles.Len())
	for _, name := range d.profiles.Keys() {
		if entry, ok := d.profiles.Peek(name); ok {
			selectorByName[name] = entry.selector
		}
	}
	d.profilesLock.RUnlock()

	result := make(map[cgroupModel.WorkloadSelector]int64, len(selectorByName))
	files, err := os.ReadDir(d.directoryPath)
	if err != nil {
		seclog.Warnf("couldn't list files in %s, %s metric may be inaccurate: %v", d.directoryPath, metrics.MetricSecurityProfileV2ProfileSize, err)
		return result
	}

	for _, file := range files {
		if _, err := config.ParseStorageFormat(filepath.Ext(file.Name())); err != nil {
			continue
		}
		selector, ok := selectorByName[profileNameFromFile(file.Name())]
		if !ok {
			continue
		}
		info, err := os.Stat(filepath.Join(d.directoryPath, file.Name()))
		if err != nil {
			continue
		}
		result[selector] += info.Size()
	}

	return result
}

// ShortImagesBySelector returns the short image of each stored profile that has one, keyed by workload selector
func (d *Directory) ShortImagesBySelector() map[cgroupModel.WorkloadSelector]string {
	d.profilesLock.RLock()
	defer d.profilesLock.RUnlock()

	result := make(map[cgroupModel.WorkloadSelector]string, d.profiles.Len())
	for _, entry := range d.profiles.Values() {
		if entry.shortImage != "" {
			result[entry.selector] = entry.shortImage
		}
	}
	return result
}

// GetStorageType returns the storage type
func (d *Directory) GetStorageType() config.StorageType {
	return config.LocalStorage
}

// SendTelemetry sends telemetry for the current storage
func (d *Directory) SendTelemetry(sender statsd.ClientInterface) {
	d.profilesLock.RLock()
	// send the count of dumps stored locally
	if count := d.profiles.Len(); count > 0 {
		_ = sender.Gauge(metrics.MetricActivityDumpLocalStorageCount, float64(count), nil, 1.0)
	}
	d.profilesLock.RUnlock()

	d.SendDeletedTelemetry(sender, metrics.MetricActivityDumpLocalStorageDeleted)
}

// SendDeletedTelemetry sends the count of the profiles deleted from the local storage since the last call, per
// workload and reason, under the provided metric name.
func (d *Directory) SendDeletedTelemetry(sender statsd.ClientInterface, metricName string) {
	d.profilesLock.Lock()
	deleted := d.deleted
	d.deleted = make(map[deletedProfileKey]uint64)
	d.profilesLock.Unlock()

	for key, count := range deleted {
		tags := []string{"reason:" + key.reason}
		if key.selector.IsReady() {
			tags = metrics.WithProfileShortImage(append(tags,
				"profile_image_name:"+key.selector.Image,
				"profile_image_tag:"+key.selector.Tag,
			), key.shortImage)
		}
		_ = sender.Count(metricName, int64(count), tags, 1.0)
	}
}

func compressWithGZip(filename string, rawBuf []byte) (*bytes.Buffer, error) {
	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	zw.Name = strings.TrimSuffix(filename, ".gz")
	zw.ModTime = time.Now()

	if _, err := zw.Write(rawBuf); err != nil {
		return nil, fmt.Errorf("couldn't compress activity dump: %w", err)
	}
	// Closing the gzip stream also flushes it
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("couldn't compress activity dump: %w", err)
	}

	return &buf, nil
}
