package checker

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Store only the affected login identities and check times. Never save
// credentials, CLI output or the service token.
func (svc *ServiceConfig) loadLoginOutages() error {
	if svc.HarnessLoginOutagesFile == "" {
		return nil
	}
	if svc.LLMBridgeRoute != harnessLoginProblemsRoute {
		return errors.New("harness_login_outages_file requires the harness login problems route")
	}
	path, err := expandLeadingHomeDirectory(svc.HarnessLoginOutagesFile)
	if err != nil {
		return err
	}
	svc.HarnessLoginOutagesFile = path
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &svc.openLoginProblems); err != nil {
		return fmt.Errorf("read harness login outages from %s: %w", path, err)
	}
	if svc.openLoginProblems == nil {
		return fmt.Errorf("missing login outage list in %s", path)
	}
	for _, problem := range svc.openLoginProblems {
		if !problem.valid() {
			return fmt.Errorf("invalid login outage in %s", path)
		}
	}
	return nil
}

func (monitor *harnessLoginMonitor) save(path string) error {
	if path == "" || maps.Equal(monitor.saved, monitor.pending) {
		return nil
	}
	if err := writeLoginOutages(path, monitor.pending); err != nil {
		return fmt.Errorf("save harness login outages: %w", err)
	}
	monitor.saved = maps.Clone(monitor.pending)
	return nil
}

func writeLoginOutages(path string, pending map[loginKey]loginProblem) error {
	if len(pending) == 0 {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(slices.Collect(maps.Values(pending)))
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
