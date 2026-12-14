// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package settingsimpl implements the interface for the settings component
package settingsimpl

import (
	"html"
	"maps"
	"net/http"
	"sync"

	json "github.com/json-iterator/go"
	"github.com/mohae/deepcopy"
	"go.yaml.in/yaml/v3"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	settingsdef "github.com/DataDog/datadog-agent/comp/core/settings/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// Provides defines the output of the settings component.
type Provides struct {
	compdef.Out

	Comp                        settingsdef.Component
	FullEndpoint                api.AgentEndpointProvider
	FullEndpointWithoutDefaults api.AgentEndpointProvider
	ListEndpoint                api.AgentEndpointProvider
	GetEndpoint                 api.AgentEndpointProvider
	SetEndpoint                 api.AgentEndpointProvider
}

// Requires defines the dependencies of the settings component.
type Requires struct {
	compdef.In

	Log    log.Component
	Params settingsdef.Params
}

type settingsRegistry struct {
	rwMutex  sync.RWMutex
	settings map[string]settingsdef.RuntimeSetting
	log      log.Component
	config   config.Component
}

// RuntimeSettings returns all runtime configurable settings
func (s *settingsRegistry) RuntimeSettings() map[string]settingsdef.RuntimeSetting {
	s.rwMutex.RLock()
	defer s.rwMutex.RUnlock()
	settingsCopy := map[string]settingsdef.RuntimeSetting{}
	maps.Copy(settingsCopy, s.settings)
	return settingsCopy
}

// GetRuntimeSetting returns the value of a runtime configurable setting
func (s *settingsRegistry) GetRuntimeSetting(setting string) (interface{}, error) {
	s.rwMutex.RLock()
	defer s.rwMutex.RUnlock()
	if _, ok := s.settings[setting]; !ok {
		return nil, &settingsdef.SettingNotFoundError{Name: setting}
	}
	return s.settings[setting].Get(s.config)
}

// SetRuntimeSetting changes the value of a runtime configurable setting
func (s *settingsRegistry) SetRuntimeSetting(setting string, value interface{}, source model.Source) error {
	s.rwMutex.Lock()
	defer s.rwMutex.Unlock()
	if _, ok := s.settings[setting]; !ok {
		return &settingsdef.SettingNotFoundError{Name: setting}
	}
	return s.settings[setting].Set(s.config, value, source)
}

// Extract the common logic into a private helper function
func (s *settingsRegistry) getFullConfigHandler(includeDefaults bool, namespaces ...string) http.HandlerFunc {
	requiresUniqueNs := len(namespaces) == 1 && namespaces[0] != ""
	requiresAllNamespaces := len(namespaces) == 0

	// We want to create a unique list of namespaces.
	uniqueNamespaces := map[string]struct{}{}
	for _, k := range namespaces {
		uniqueNamespaces[k] = struct{}{}
		if k == "" {
			requiresAllNamespaces = true
			break
		}
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		nsSettings := map[string]interface{}{}

		var allSettings map[string]interface{}
		if includeDefaults {
			allSettings = s.config.AllSettings()
		} else {
			allSettings = s.config.AllSettingsWithoutDefault()
		}

		if !requiresAllNamespaces {
			for ns := range uniqueNamespaces {
				if val, ok := allSettings[ns]; ok {
					nsSettings[ns] = val
				}
			}
		}

		var runtimeConfig []byte
		var err error
		if requiresUniqueNs {
			// This special case is to respect previous behavior not to display
			// a yaml root entry with the name of the namespace.
			runtimeConfig, err = yaml.Marshal(nsSettings[namespaces[0]])
		} else if requiresAllNamespaces {
			runtimeConfig, err = yaml.Marshal(allSettings)
		} else {
			runtimeConfig, err = yaml.Marshal(nsSettings)
		}
		if err != nil {
			s.log.Errorf("Unable to marshal runtime config response: %s", err)
			body, _ := json.Marshal(map[string]string{"error": err.Error()})
			http.Error(w, string(body), http.StatusInternalServerError)
			return
		}

		scrubbed, err := scrubber.ScrubYaml(runtimeConfig)
		if err != nil {
			s.log.Errorf("Unable to scrub sensitive data from runtime config: %s", err)
			body, _ := json.Marshal(map[string]string{"error": err.Error()})
			http.Error(w, string(body), http.StatusInternalServerError)
			return
		}

		_, _ = w.Write(scrubbed)
	}
}

func (s *settingsRegistry) GetFullConfig(namespaces ...string) http.HandlerFunc {
	return s.getFullConfigHandler(true, namespaces...)
}

func (s *settingsRegistry) GetFullConfigWithoutDefaults(namespaces ...string) http.HandlerFunc {
	return s.getFullConfigHandler(false, namespaces...)
}

func (s *settingsRegistry) GetFullConfigBySource() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		settings := s.config.AllSettingsBySource()
		// scrub each config layer separately to avoid hitting scrubber size limits
		for source, setting := range settings {
			// deepcopy the config layer to avoid accidentally updating the original config object
			setting = deepcopy.Copy(setting)
			scrubber.ScrubDataObj(&setting)
			settings[source] = setting
		}

		jsonData, err := json.Marshal(settings)
		if err != nil {
			s.log.Errorf("Unable to marshal config by layer: %s", err)
			body, _ := json.Marshal(map[string]string{"error": err.Error()})
			http.Error(w, string(body), http.StatusInternalServerError)
			return
		}

		_, _ = w.Write(jsonData)
	}
}

func (s *settingsRegistry) ListConfigurable(w http.ResponseWriter, _ *http.Request) {
	configurableSettings := make(map[string]settingsdef.RuntimeSettingResponse)
	for name, setting := range s.RuntimeSettings() {
		configurableSettings[name] = settingsdef.RuntimeSettingResponse{
			Description: setting.Description(),
			Hidden:      setting.Hidden(),
		}
	}
	body, err := json.Marshal(configurableSettings)
	if err != nil {
		s.log.Errorf("Unable to marshal runtime configurable settings list response: %s", err)
		body, _ := json.Marshal(map[string]string{"error": err.Error()})
		http.Error(w, string(body), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(body)
}

func (s *settingsRegistry) GetValue(w http.ResponseWriter, r *http.Request) {
	setting := r.PathValue("setting")

	s.log.Infof("Got a request to read a setting value: %s", setting)

	val, err := s.GetRuntimeSetting(setting)
	if err != nil {
		body, _ := json.Marshal(map[string]string{"error": err.Error()})
		switch err.(type) {
		case *settingsdef.SettingNotFoundError:
			http.Error(w, string(body), http.StatusBadRequest)
		default:
			http.Error(w, string(body), http.StatusInternalServerError)
		}
		return
	}

	resp := map[string]interface{}{"value": val}
	if r.URL.Query().Get("sources") == "true" {
		resp["sources_value"] = s.config.GetAllSources(setting)
	}

	body, err := json.Marshal(resp)
	if err != nil {
		s.log.Errorf("Unable to marshal runtime setting value response: %s", err)
		body, _ := json.Marshal(map[string]string{"error": err.Error()})
		http.Error(w, string(body), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(body)
}

func (s *settingsRegistry) SetValue(w http.ResponseWriter, r *http.Request) {
	setting := r.PathValue("setting")

	s.log.Infof("Got a request to change a setting: %s", setting)
	_ = r.ParseForm()
	value := html.UnescapeString(r.Form.Get("value"))

	if err := s.SetRuntimeSetting(setting, value, model.SourceCLI); err != nil {
		body, _ := json.Marshal(map[string]string{"error": err.Error()})
		switch err.(type) {
		case *settingsdef.SettingNotFoundError:
			http.Error(w, string(body), http.StatusBadRequest)
		default:
			http.Error(w, string(body), http.StatusInternalServerError)
		}
		return
	}

	w.WriteHeader(http.StatusOK)
}

func NewComponent(deps Requires) Provides {
	s := &settingsRegistry{
		settings: deps.Params.Settings,
		log:      deps.Log,
		config:   deps.Params.Config,
	}
	s.listenToConfig()
	return Provides{
		Comp:                        s,
		FullEndpoint:                api.NewAgentEndpointProvider(s.GetFullConfig(deps.Params.Namespaces...), "/config", "GET"),
		FullEndpointWithoutDefaults: api.NewAgentEndpointProvider(s.GetFullConfigWithoutDefaults(deps.Params.Namespaces...), "/config/without-defaults", "GET"),
		ListEndpoint:                api.NewAgentEndpointProvider(s.ListConfigurable, "/config/list-runtime", "GET"),
		GetEndpoint:                 api.NewAgentEndpointProvider(s.GetValue, "/config/{setting}", "GET"),
		SetEndpoint:                 api.NewAgentEndpointProvider(s.SetValue, "/config/{setting}", "POST"),
	}
}

// listenToConfig forwards config updates to the runtime settings that apply their config value.
func (s *settingsRegistry) listenToConfig() {
	var listeners []settingsdef.ConfigListener
	for _, setting := range s.settings {
		if listener, ok := setting.(settingsdef.ConfigListener); ok {
			listeners = append(listeners, listener)
		}
	}
	if s.config == nil || len(listeners) == 0 {
		return
	}
	s.config.OnUpdate(func(setting string, _ model.Source, _, newValue any, _ uint64, _ model.Source) {
		for _, listener := range listeners {
			listener.OnConfigUpdate(s.config, setting, newValue)
		}
	})
}
