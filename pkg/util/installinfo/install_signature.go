// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package installinfo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// InstallSignatureFileName is the name of the install signature file, next to the Agent configuration file.
const InstallSignatureFileName = "install.json"

// InstallSignature identifies an installation of the Agent. It is the content of the install signature file.
type InstallSignature struct {
	// InstallID is a random UUID that identifies the installation.
	InstallID string
	// InstallType is how the Agent was installed, for example `manual` or `docker_manual`.
	InstallType string
	// InstallTime is the time of the installation, in seconds since the Unix epoch.
	InstallTime int64
}

// installSignatureFile is the JSON format of the install signature file. The writers of the file don't agree on the
// type of `install_time`: the trace-agent writes a number, and the installers write a string.
type installSignatureFile struct {
	InstallID   string          `json:"install_id"`
	InstallType string          `json:"install_type"`
	InstallTime json.RawMessage `json:"install_time"`
}

// ReadOrCreateInstallSignature returns the install signature in the install signature file of dir. When the file
// doesn't exist, it creates the file with a new signature, of type installType.
//
// It never replaces an existing file. When another process creates the file at the same time, it returns the
// signature of the file that the other process wrote. It returns an error when the file exists but isn't a valid
// signature.
func ReadOrCreateInstallSignature(dir string, installType string) (InstallSignature, error) {
	return readOrCreateInstallSignature(dir, installType, time.Now(), uuid.NewString())
}

func readOrCreateInstallSignature(dir string, installType string, now time.Time, installID string) (InstallSignature, error) {
	if dir == "" {
		return InstallSignature{}, errors.New("no configuration directory")
	}
	path := filepath.Join(dir, InstallSignatureFileName)

	sig, err := readInstallSignature(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return sig, err
	}

	sig = InstallSignature{
		InstallID:   strings.ToLower(installID),
		InstallType: installType,
		InstallTime: now.Unix(),
	}
	created, err := createInstallSignature(path, sig)
	if err != nil {
		return InstallSignature{}, err
	}
	if !created {
		// Another process created the file first: use its signature.
		return readInstallSignature(path)
	}
	return sig, nil
}

func readInstallSignature(path string) (InstallSignature, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return InstallSignature{}, err
	}

	var file installSignatureFile
	if err := json.Unmarshal(data, &file); err != nil {
		return InstallSignature{}, fmt.Errorf("invalid install signature file %s: %w", path, err)
	}
	if file.InstallID == "" {
		return InstallSignature{}, fmt.Errorf("invalid install signature file %s: no install_id", path)
	}
	installTime, err := parseInstallTime(file.InstallTime)
	if err != nil {
		return InstallSignature{}, fmt.Errorf("invalid install signature file %s: %w", path, err)
	}

	return InstallSignature{
		InstallID:   file.InstallID,
		InstallType: file.InstallType,
		InstallTime: installTime,
	}, nil
}

// parseInstallTime parses an install time that is a JSON number or a JSON string that holds a number.
func parseInstallTime(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 {
		return 0, errors.New("no install_time")
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("install_time %s is neither a number nor a string", raw)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("install_time %q isn't a number: %w", s, err)
	}
	return n, nil
}

// createInstallSignature writes sig to a new file at path. It returns false, and no error, when the file already
// exists.
func createInstallSignature(path string, sig InstallSignature) (bool, error) {
	data, err := json.Marshal(map[string]any{
		"install_id":   sig.InstallID,
		"install_type": sig.InstallType,
		"install_time": sig.InstallTime,
	})
	if err != nil {
		return false, err
	}

	// Write a temporary file, then link it to path. The link fails when path exists, so this never replaces a file
	// that another process wrote, and readers never see a partly written file.
	tmp, err := os.CreateTemp(filepath.Dir(path), InstallSignatureFileName+".*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}

	err = os.Link(tmp.Name(), path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}

	// Some filesystems, such as some bind mounts and network filesystems, don't support hard links. Create the file
	// exclusively instead. This also never replaces an existing file, but a reader can see the file before it is
	// completely written.
	log.Debugf("Unable to link the install signature file, creating it directly: %v", err)
	return createInstallSignatureExclusive(path, data)
}

// createInstallSignatureExclusive writes data to a new file at path. It returns false, and no error, when the file
// already exists.
func createInstallSignatureExclusive(path string, data []byte) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return false, err
	}
	return true, nil
}
