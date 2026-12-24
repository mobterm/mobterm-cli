package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

const integrationPreferencePrefix = "integration-disabled-"

func integrationPreferenceFile(agent string) string {
	return integrationPreferencePrefix + agent
}

// Keep an explicit uninstall distinct from an Agent that has never been
// configured. The private marker survives upgrades and ordinary reinstalls.
func integrationOptedOut(s Store, agent string) (bool, error) {
	if !registeredAgent(agent) {
		return false, errors.New("invalid integration")
	}
	path := filepath.Join(s.Dir, integrationPreferenceFile(agent))
	b, err := secureRead(path, 128)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := nativeMigrationNode(path); err != nil {
		return false, err
	}
	if string(b) != "mobterm-cli disabled v1 "+agent+"\n" {
		return false, errors.New("invalid integration preference")
	}
	return true, nil
}

// Stop automatic setup before removing any component. Clear the marker only
// after an explicit install succeeds. Whole-CLI uninstall uses its own journal.
func setIntegrationOptOut(ctx context.Context, s Store, agent string, disabled bool) error {
	if !disabled {
		if current, err := integrationOptedOut(s, agent); err != nil || !current {
			return err
		}
	}
	unlock, err := s.lockHookChange(ctx, agent, "", false)
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkUninstallFence(s); err != nil {
		return err
	}
	current, err := integrationOptedOut(s, agent)
	if err != nil || current == disabled {
		return err
	}
	path := filepath.Join(s.Dir, integrationPreferenceFile(agent))
	if disabled {
		return atomicWrite(path, []byte("mobterm-cli disabled v1 "+agent+"\n"), 0600)
	}
	// Do not clear a newer removal if it won the lock after installation.
	for _, component := range agentCompatibilities[agent].components {
		if ok, e := reconcileCandidate(s, agent, component); e != nil || !ok {
			return errors.New("integration ownership changed")
		}
	}
	return os.Remove(path)
}
