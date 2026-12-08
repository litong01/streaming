package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"streaming/internal/avcontrol"
	"streaming/internal/config"
)

const backupFormatVersion = 1

type backupBundle struct {
	Version    int                    `yaml:"version" json:"version"`
	ExportedAt string                 `yaml:"exportedAt" json:"exportedAt"`
	Streaming  *backupStreamingConfig `yaml:"streaming" json:"streaming"`
	AVControl  string                 `yaml:"avControl,omitempty" json:"avControl,omitempty"`
}

type backupStreamingConfig struct {
	SchemaVersion       int    `yaml:"schemaVersion" json:"schemaVersion"`
	SmpHost             string `yaml:"smpHost" json:"smpHost"`
	SmpPort             int    `yaml:"smpPort" json:"smpPort"`
	SmpUsername         string `yaml:"smpUsername" json:"smpUsername"`
	SmpPassword         string `yaml:"smpPassword" json:"smpPassword"`
	HTTPPort            int    `yaml:"httpPort" json:"httpPort"`
	PollIntervalSeconds int    `yaml:"pollIntervalSeconds" json:"pollIntervalSeconds"`
	AutoVolume          bool   `yaml:"autoVolume" json:"autoVolume"`
}

func (s *Server) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	cfg := s.store.Get()
	bundle := backupBundle{
		Version:    backupFormatVersion,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Streaming: &backupStreamingConfig{
			SchemaVersion:       cfg.SchemaVersion,
			SmpHost:             cfg.SmpHost,
			SmpPort:             cfg.SmpPort,
			SmpUsername:         cfg.SmpUsername,
			SmpPassword:         cfg.SmpPassword,
			HTTPPort:            cfg.HTTPPort,
			PollIntervalSeconds: cfg.PollIntervalSeconds,
			AutoVolume:          cfg.AutoVolume,
		},
	}

	if s.av != nil {
		avData, err := s.av.ExportYAML()
		if err != nil {
			writeAVConfigError(w, err)
			return
		}
		bundle.AVControl = string(avData)
	}

	out, err := yaml.Marshal(bundle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to encode configuration"})
		return
	}

	w.Header().Set("Content-Type", "application/x-yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="streaming-config.yaml"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read upload"})
		return
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "configuration file is empty"})
		return
	}

	var bundle backupBundle
	if err := yaml.Unmarshal(body, &bundle); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid configuration file: %v", err)})
		return
	}
	if bundle.Version != 0 && bundle.Version != backupFormatVersion {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("unsupported backup version %d", bundle.Version),
		})
		return
	}
	if bundle.Streaming == nil && strings.TrimSpace(bundle.AVControl) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "file does not contain streaming or AV control configuration",
		})
		return
	}

	current := s.store.Get()
	var next config.Config
	hasStreaming := bundle.Streaming != nil
	if hasStreaming {
		next, err = validateImportedStreaming(bundle.Streaming)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	hasAV := strings.TrimSpace(bundle.AVControl) != "" && s.av != nil
	if hasAV {
		if _, err := avcontrol.Parse([]byte(bundle.AVControl)); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}

	if hasStreaming {
		if err := s.store.Save(next); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	if hasAV {
		if err := s.av.ImportYAML([]byte(bundle.AVControl)); err != nil {
			writeAVConfigError(w, err)
			return
		}
	}

	httpPort := current.HTTPPort
	portChanged := false
	if hasStreaming {
		httpPort = next.HTTPPort
		portChanged = next.HTTPPort != current.HTTPPort
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"httpPort":    httpPort,
		"portChanged": portChanged,
	})
	if portChanged {
		go s.restart()
	}
}

func validateImportedStreaming(in *backupStreamingConfig) (config.Config, error) {
	next := config.Default()
	next.SchemaVersion = config.CurrentSchemaVersion
	next.SmpHost = strings.TrimSpace(in.SmpHost)
	next.SmpPort = in.SmpPort
	if next.SmpPort == 0 {
		next.SmpPort = config.DefaultSmpPort
	}
	next.SmpUsername = strings.TrimSpace(in.SmpUsername)
	next.SmpPassword = in.SmpPassword
	next.HTTPPort = in.HTTPPort
	if next.HTTPPort == 0 {
		next.HTTPPort = config.DefaultHTTPPort
	}
	next.PollIntervalSeconds = in.PollIntervalSeconds
	if next.PollIntervalSeconds <= 0 {
		next.PollIntervalSeconds = config.DefaultPollIntervalSeconds
	}
	next.AutoVolume = in.AutoVolume

	if next.SmpHost != "" || next.SmpUsername != "" {
		host, port, err := config.ParseHostPort(next.SmpHost, next.SmpPort)
		if err != nil {
			return config.Config{}, err
		}
		next.SmpHost = host
		next.SmpPort = port
		if err := next.Validate(); err != nil {
			return config.Config{}, err
		}
		return next, nil
	}

	if next.SmpPort < 1 || next.SmpPort > 65535 {
		return config.Config{}, fmt.Errorf("SMP port must be between 1 and 65535")
	}
	if next.HTTPPort < 1024 || next.HTTPPort > 65535 {
		return config.Config{}, fmt.Errorf("HTTP port must be between 1024 and 65535")
	}
	return next, nil
}
