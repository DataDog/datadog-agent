// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package initialize

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// ResolveSecrets merges all the secret values from origin into config. Secret values
// are identified by a value of the form "ENC[key]" where key is the secret key.
// See: https://github.com/DataDog/datadog-agent/blob/main/docs/agent/secrets.md
func ResolveSecrets(config pkgconfigmodel.Config, secretResolver secrets.Component, origin string) error {
	log.Info("Starting to resolve secrets")

	var multiBackends map[string]secrets.SecretBackendConfig
	if err := structure.UnmarshalKey(config, "multi_secret_backends", &multiBackends); err != nil {
		log.Warnf("multi_secret_backends: %v", err)
	}

	// We have to init the secrets package before we can use it to decrypt
	// anything.
	secretResolver.Configure(secrets.ConfigParams{
		Type:                         config.GetString("secret_backend_type"),
		Config:                       config.GetStringMap("secret_backend_config"),
		MultiBackends:                multiBackends,
		Command:                      config.GetString("secret_backend_command"),
		Arguments:                    config.GetStringSlice("secret_backend_arguments"),
		Timeout:                      config.GetInt("secret_backend_timeout"),
		MaxSize:                      config.GetInt("secret_backend_output_max_size"),
		RefreshInterval:              config.GetInt("secret_refresh_interval"),
		RefreshIntervalScatter:       config.GetBool("secret_refresh_scatter"),
		GroupExecPerm:                config.GetBool("secret_backend_command_allow_group_exec_perm"),
		RemoveLinebreak:              config.GetBool("secret_backend_remove_trailing_line_break"),
		RunPath:                      config.GetString("run_path"),
		AuditFileMaxSize:             config.GetInt("secret_audit_file_max_size"),
		ScopeIntegrationToNamespace:  config.GetBool("secret_scope_integration_to_their_k8s_namespace"),
		AllowedNamespace:             config.GetStringSlice("secret_allowed_k8s_namespace"),
		ImageToHandle:                config.GetStringMapStringSlice("secret_image_to_handle"),
		APIKeyFailureRefreshInterval: config.GetInt("secret_refresh_on_api_key_failure_interval"),
	})

	if config.GetString("secret_backend_command") != "" || config.GetString("secret_backend_type") != "" || len(multiBackends) > 0 {
		// Viper doesn't expose the final location of the file it
		// loads. Since we are searching for 'datadog.yaml' in multiple
		// locations we let viper determine the one to use before
		// updating it.
		yamlConf, err := yaml.Marshal(config.AllSettings())
		if err != nil {
			return fmt.Errorf("unable to marshal configuration to YAML to decrypt secrets: %w", err)
		}

		secretResolver.SubscribeToChanges(func(handle, settingOrigin string, settingPath []string, _, newValue any) {
			if origin != settingOrigin {
				return
			}
			if err := configAssignAtPath(config, settingPath, newValue); err != nil {
				log.Errorf("Could not assign new value of secret %s (%+q) to config: %s", handle, settingPath, err)
			}
		})
		if _, err = secretResolver.Resolve(yamlConf, origin, "", "", true); err != nil {
			return fmt.Errorf("unable to decrypt secrets in the configuration: %v", err)
		}
	}
	log.Info("Finished resolving secrets")
	return nil
}

// confgAssignAtPath assigns a value to the given setting of the config
// This works around viper issues that prevent us from assigning to fields that have a dot in the
// name (example: 'additional_endpoints.http://url.com') and also allows us to assign to individual
// elements of a slice of items (example: 'proxy.no_proxy.0' to assign index 0 of 'no_proxy')
func configAssignAtPath(config pkgconfigmodel.Config, settingPath []string, newValue any) error {
	settingName := strings.Join(settingPath, ".")
	if config.IsKnown(settingName) {
		config.Set(settingName, newValue, pkgconfigmodel.SourceSecret)
		return nil
	}

	// Trying to assign to an unknown config field can happen when trying to set a
	// value inside of a compound object (a slice or a map) which allows arbitrary key
	// values. Some settings where this happens include `additional_endpoints`, or
	// `kubernetes_node_annotations_as_tags`, etc. Since these arbitrary keys can
	// contain a '.' character, we are unable to use the standard `config.Set` method.
	// Instead, we remove trailing elements from the end of the path until we find a known
	// config field, then modify the compound object at that point through config.SetWithLock,
	// using the trailing elements to find the value to replace.
	//
	// Example with the follow configuration:
	//
	//    process_config:
	//      additional_endpoints:
	//        http://url.com:
	//         - ENC[handle_to_password]
	//
	// Calling this function like:
	//
	//   configAssignAtPath(config, ['process_config', 'additional_endpoints', 'http://url.com', '0'], 'password')
	//
	// This is split into:
	//   ['process_config', 'additional_endpoints']  // a known config field
	// and:
	//   ['http://url.com', '0']                     // trailing elements
	//
	// This function will effectively do:
	//
	// config.SetWithLock('process_config.additional_endpoints', SourceSecret, func(original, _) {
	//     original['http://url.com'][0] = 'password'
	//     return original, true
	// })

	trailingElements := make([]string, 0, len(settingPath))
	// copy the path and hold onto the original, useful for error messages
	path := slices.Clone(settingPath)
	for {
		if len(path) == 0 {
			return fmt.Errorf("unknown config setting '%s'", settingPath)
		}
		// get the last element from the path and add it to the trailing elements
		lastElem := path[len(path)-1]
		trailingElements = append(trailingElements, lastElem)
		// remove that element from the path and see if we've reached a known field
		path = path[:len(path)-1]
		settingName = strings.Join(path, ".")
		if config.IsKnown(settingName) {
			break
		}
	}
	slices.Reverse(trailingElements)

	var updateErr error
	config.SetWithLock(settingName, pkgconfigmodel.SourceSecret, func(startingValue interface{}, _ pkgconfigmodel.Source) (interface{}, bool) {
		iterateValue := startingValue
		// Iterate down until we find the final object that we are able to modify.
		for k, elem := range trailingElements {
			switch modifyValue := iterateValue.(type) {
			case map[string]interface{}:
				if k == len(trailingElements)-1 {
					modifyValue[elem] = newValue
				} else {
					iterateValue = modifyValue[elem]
				}
			case map[interface{}]interface{}:
				if k == len(trailingElements)-1 {
					if index, err := strconv.Atoi(elem); err == nil {
						if _, exists := modifyValue[index]; exists {
							modifyValue[index] = newValue
							continue
						}
					}
					modifyValue[elem] = newValue
				} else {
					iterateValue = modifyValue[elem]
				}
			case map[string]string:
				if k == len(trailingElements)-1 {
					modifyValue[elem] = fmt.Sprint(newValue)
				} else {
					iterateValue = modifyValue[elem]
				}
			case map[string][]string:
				if k == len(trailingElements)-1 {
					switch values := newValue.(type) {
					case string:
						modifyValue[elem] = []string{values}
					case []string:
						modifyValue[elem] = values
					case []interface{}:
						converted := make([]string, len(values))
						for i, v := range values {
							converted[i] = fmt.Sprint(v)
						}
						modifyValue[elem] = converted
					default:
						updateErr = fmt.Errorf("cannot assign value of type %T to setting '%s' of type %T", newValue, settingPath, iterateValue)
						return nil, false
					}
				} else {
					iterateValue = modifyValue[elem]
				}
			case []string:
				index, err := strconv.Atoi(elem)
				if err != nil {
					updateErr = err
					return nil, false
				}
				if index >= len(modifyValue) {
					updateErr = fmt.Errorf("index out of range %d >= %d", index, len(modifyValue))
					return nil, false
				}
				if k == len(trailingElements)-1 {
					modifyValue[index] = fmt.Sprintf("%s", newValue)
				} else {
					iterateValue = modifyValue[index]
				}
			case []interface{}:
				index, err := strconv.Atoi(elem)
				if err != nil {
					updateErr = err
					return nil, false
				}
				if index >= len(modifyValue) {
					updateErr = fmt.Errorf("index out of range %d >= %d", index, len(modifyValue))
					return nil, false
				}
				if k == len(trailingElements)-1 {
					modifyValue[index] = newValue
				} else {
					iterateValue = modifyValue[index]
				}
			default:
				updateErr = fmt.Errorf("cannot assign to setting '%s' of type %T", settingPath, iterateValue)
				return nil, false
			}
		}
		return startingValue, true
	})
	return updateErr
}
