package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A crash during fence release must not restart hook cleanup or remove a
// binary whose owner confirmed that it would remain. The private checkpoint
// admits only release of matching fences.
func retainedUninstallPreview(s Store, bin, mode, operation string, allowPartial bool) (uninstallInventory, bool) {
	var previous uninstallPlan
	receipt := filepath.Join(installMetadataDir(bin), uninstallReceipt)
	if err := readInstallJSON(receipt, 64<<10, &previous); err != nil || previous.State != "partial" || !previous.AllowPartial || !slices.Contains(previous.Steps, "releasing_fences") {
		return uninstallInventory{}, false
	}
	pr, err := readInstallProvenance(bin)
	if err == nil && pr.Generation != previous.InstallGeneration {
		return uninstallInventory{}, false
	}
	if previous.Mode != mode || previous.Operation != operation || !allowPartial {
		return uninstallInventory{}, false
	}
	p := uninstallInventory{uninstallPlan: previous, releaseOnly: true}
	p.State = "preview"
	p.Blockers = []string{}
	p.Digest = digest("fence-release:" + hookInputDigest(previous))
	identity, imageErr := uninstallImageIdentity(bin)
	if err != nil || imageErr != nil || previous.Binary != bin || previous.Receipt != receipt ||
		!officialInstallPath(bin) || !sameImageNode(pr.FileID, imageFileID(bin)) || !strings.HasPrefix(identity, pr.Hash+":") || identity != previous.Image ||
		!slices.ContainsFunc(p.Configs, func(path string) bool { return sameInstallScope(path, s.Dir) }) {
		p.block("fence_release_unverified")
	}
	return p, true
}

func finishRetainedUninstall(ctx context.Context, p uninstallPlan) uninstallPlan {
	p.State = "partial"
	incomplete := func() uninstallPlan {
		p.Blockers = append(p.Blockers, "fence_release_incomplete")
		return p
	}
	meta := installMetadataDir(p.Binary)
	owners, err := readScopeOwners(meta)
	if err != nil {
		return incomplete()
	}
	for _, path := range p.Configs {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		cfg := Store{path}
		if !slices.ContainsFunc(p.Configs, func(alias string) bool {
			owner, ok := owners[alias]
			if !ok || !sameInstallScope(alias, path) {
				return false
			}
			if registeredScopeCurrent(cfg, owner) {
				return true
			}
			// Standard removal can also bind a restored directory to a
			// fresh confirmation. Only release this operation's exact fence.
			id, e := cfg.existingInstallation()
			return p.Mode == "standard" && e == nil && id == owner.Installation && slices.Contains(p.Installations, id)
		}) {
			return incomplete()
		}
		unlock, err := cfg.lock(ctx)
		if err != nil {
			return incomplete()
		}
		var fence maintenanceFence
		file := filepath.Join(path, uninstallFence)
		err = doctorReadJSON(file, 4096, &fence)
		if err == nil {
			if fence != (maintenanceFence{p.Binary, p.InstallGeneration, p.Operation}) {
				unlock()
				return incomplete()
			}
			err = os.Remove(file)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			err = syncUninstallDirectory(path)
		}
		unlock()
		if err != nil {
			return incomplete()
		}
	}
	marker := filepath.Join(meta, "maintenance")
	raw, err := secureRead(marker, 1024)
	if err == nil {
		if string(raw) != p.Operation+"\n" || os.Remove(marker) != nil {
			return incomplete()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return incomplete()
	}
	p.Steps = slices.DeleteFunc(p.Steps, func(step string) bool { return step == "releasing_fences" })
	p.Steps = append(p.Steps, "installation_retained")
	p.Retained = slices.DeleteFunc(p.Retained, func(item string) bool { return item == "maintenance_fence" })
	if err := (Store{meta}).writeJSON(uninstallReceipt, p); err != nil {
		p.State = "unknown"
	}
	return p
}

func syncUninstallDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
