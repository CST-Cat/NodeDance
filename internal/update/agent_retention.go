package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type agentUpdateConfig struct {
	Server      string `json:"server"`
	Credential  string `json:"credential"`
	AgentID     string `json:"agentId"`
	NodeID      string `json:"nodeId"`
	CAFile      string `json:"caFile"`
	Development bool   `json:"development"`
}

func readAgentUpdateJSON(ctx context.Context, configPath, endpoint string, data any) (agentUpdateConfig, error) {
	var config agentUpdateConfig
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return config, err
	}
	address, err := url.Parse(config.Server)
	if err != nil || address.User != nil || address.Host == "" || address.Scheme != "https" && !(address.Scheme == "http" && config.Development && net.ParseIP(address.Hostname()).IsLoopback()) {
		return config, errors.New("invalid Agent Core URL")
	}
	client, err := healthClient(config.CAFile, "")
	if err != nil {
		return config, err
	}
	client.Timeout = 10 * time.Second
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(config.Server, "/")+endpoint, nil)
	if err != nil {
		return config, err
	}
	request.Header.Set("Authorization", "Bearer "+config.Credential)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "NodeDance")
	response, err := client.Do(request)
	if err != nil {
		return config, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return config, fmt.Errorf("Agent update settings request returned HTTP %d", response.StatusCode)
	}
	return config, json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(data)
}

func MaintainAgentBackups(ctx context.Context, configPath string) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	dataDir := filepath.Dir(configPath)
	var applied BackupSettings
	var lastError string
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		var settings BackupSettings
		_, err := readAgentUpdateJSON(ctx, configPath, AgentBackupSettingsPath, &settings)
		if err == nil && settings != applied {
			err = applyAgentBackupSettings(ctx, dataDir, settings)
			if err == nil {
				applied = settings
			}
		}
		if err == nil {
			lastError = ""
		} else if ctx.Err() == nil && err.Error() != lastError {
			lastError = err.Error()
			log.Printf("Agent update backup maintenance: %v", err)
		}
		timer.Reset(time.Minute)
	}
}

func applyAgentBackupSettings(ctx context.Context, dataDir string, settings BackupSettings) error {
	if settings.RetainedVersions == 0 {
		return ErrInvalidBackupSettings
	}
	current, err := ReadBackupSettings(dataDir)
	if err != nil {
		return err
	}
	if current != settings {
		if err := SaveBackupSettings(dataDir, settings); err != nil {
			return err
		}
	}
	return ReconcileBackups(ctx, "agent", dataDir)
}
