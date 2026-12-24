// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package util

import (
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/config/model"
)

const excludedSettingsKey = "inventories_configuration_excluded_settings"

// RemoveExcludedSettings deletes the settings listed in 'inventories_configuration_excluded_settings' from a
// configuration dump. Naming a section removes everything below it.
func RemoveExcludedSettings(conf model.Reader, dump interface{}) {
	settings, ok := dump.(map[string]interface{})
	if !ok {
		return
	}
	for _, name := range conf.GetStringSlice(excludedSettingsKey) {
		// Setting names are lowercase in configuration dumps
		path := strings.Split(strings.ToLower(strings.TrimSpace(name)), ".")
		section, found := settings, true
		for _, key := range path[:len(path)-1] {
			if section, found = section[key].(map[string]interface{}); !found {
				break
			}
		}
		if found {
			delete(section, path[len(path)-1])
		}
	}
}

// RemoveExcludedSettingsFromYAML is RemoveExcludedSettings for a configuration already serialized to YAML, such as one
// fetched from another process. The input is returned as is when no setting is excluded.
func RemoveExcludedSettingsFromYAML(conf model.Reader, data string) (string, error) {
	if len(conf.GetStringSlice(excludedSettingsKey)) == 0 {
		return data, nil
	}
	var settings map[string]interface{}
	if err := yaml.Unmarshal([]byte(data), &settings); err != nil {
		return "", err
	}
	RemoveExcludedSettings(conf, settings)
	res, err := yaml.Marshal(settings)
	return string(res), err
}
