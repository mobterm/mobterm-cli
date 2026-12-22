package cli

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"
)

type runtimeSystemServicePlan struct {
	Path       string `json:"path"`
	Definition string `json:"definition"`
	Hash       string `json:"sha256"`
	UID        int    `json:"uid"`
}

func linuxSystemUnitPath(token string) string {
	return filepath.Join("/etc/systemd/system", runtimeServiceLabel(token)+".service")
}

func runtimeSystemPath(token string) string {
	if platformOS == "freebsd" {
		return filepath.Join("/usr/local/etc/rc.d", rcServiceName(token))
	}
	if platformOS == "linux" {
		return linuxSystemUnitPath(token)
	}
	return filepath.Join("/Library/LaunchDaemons", runtimeServiceLabel(token)+".plist")
}

func systemServiceUser() (string, error) {
	uid := strconv.Itoa(os.Geteuid())
	account, err := user.LookupId(uid)
	if err != nil || account.Uid != uid || account.Username == "" || account.Username == "root" || uid == "0" {
		return "", errors.New("runtime_service_user_unverified")
	}
	return account.Username, nil
}

// Prepare a fixed-account, foreground service for a system administrator. Only
// the account-owned intent is written here. The root-owned file and manager
// domain are outside this process's lifecycle authority.
func prepareSystemRuntime(ctx context.Context, s Store, key string, r runtimeRecord, bin, token string) (runtimeStatus, error) {
	var status runtimeStatus
	replay := r.Definition != nil && r.Definition.System && r.Definition.Token == r.ServiceToken
	if replay && (r.PolicySource != "administrator" || r.Executable != bin) {
		return status, errors.New("runtime_service_definition_changed")
	}
	if !replay && (!r.ManualStop || r.Definition != nil || r.DisabledSystem != nil || r.RetiredService != "" || r.ServiceToken != "") {
		return status, errors.New("runtime_stop_first")
	}
	if r.Retirement != nil || os.Geteuid() == 0 || !replay && !opaqueID.MatchString(token) {
		return status, errors.New("runtime_service_admission_denied")
	}
	live, err := observeRuntime(s, key, r)
	if err != nil || !replay && live != nil {
		return status, errors.New("runtime_stop_unconfirmed")
	}
	if !replay {
		r.PolicySource = "administrator"
		r.Executable = bin
		r.ManualStop = false
		r.SupervisionRevision = newRuntimeUUID()
		r.ServiceToken = token
		r.Recovery = runtimeRecovery{}
		r.Generation++
		r.LastOperation = ""
		r.LastDigest = ""
	}
	var raw []byte
	switch platformOS {
	case "linux":
		raw, err = serviceUnit(s, key, r)
	case "freebsd":
		raw, err = serviceRC(s, key, r)
	case "darwin":
		raw, err = servicePlist(s, key, r)
	default:
		return status, errors.New("runtime_supervision_unavailable")
	}
	if err != nil {
		return status, err
	}
	def := runtimeServiceDefinition{System: true, Token: r.ServiceToken, Path: runtimeSystemPath(r.ServiceToken), Hash: digest(string(raw))}
	if replay && *r.Definition != def {
		return status, errors.New("runtime_service_environment_changed")
	}
	if !replay {
		if _, err = os.Lstat(def.Path); !errors.Is(err, os.ErrNotExist) {
			return status, errors.New("runtime_service_definition_conflict")
		}
		// Serialize against daemon admission and late connector writes.
		unlock, err := s.lock(ctx)
		if err != nil {
			return status, err
		}
		defer unlock()
		prior, err := readRuntimeRecord(s, key)
		if err != nil || prior.Generation+1 != r.Generation || !prior.ManualStop || prior.Retirement != nil || checkUninstallFence(s) != nil {
			return status, errors.New("runtime_intent_changed")
		}
		r.Definition = &def
		if err = saveRuntimeRecord(s, key, r); err != nil {
			return status, err
		}
	}
	timeout := time.Second
	if platformOS == "freebsd" {
		timeout = rcProbeTimeout
	}
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status = runtimeProjection(probe, s, key, r, live, false)
	setRuntimeServiceLevel(probe, s, key, r, &status)
	status.SystemService = &runtimeSystemServicePlan{def.Path, string(raw), def.Hash, os.Geteuid()}
	return status, nil
}
