package cli

import (
	"context"
	"crypto/hmac"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
)

var (
	ompProfileName  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	ompReservedName = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
	errOMPDirectory = errors.New("invalid Oh My Pi configuration directory")
)

func ompProfile() (string, error) {
	profile, set := os.LookupEnv("OMP_PROFILE")
	if !set {
		profile = os.Getenv("PI_PROFILE")
	}
	return normalizeOMPProfile(profile)
}

func normalizeOMPProfile(profile string) (string, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" || profile == "default" {
		return "", nil
	}
	if !ompProfileName.MatchString(profile) || strings.HasSuffix(profile, ".") || ompReservedName.MatchString(profile) {
		return "", errOMPDirectory
	}
	return profile, nil
}

func validOMPConfig(root string) bool {
	return filepath.IsLocal(root) && strings.IndexFunc(root, unicode.IsControl) < 0
}

// Mirror @oh-my-pi/pi-utils/dirs. Only a default profile takes an explicit
// agent directory. The extensions directory never moves to XDG data storage.
func ompAgentDirectory() (string, error) {
	return ompDirectory(false)
}

func ompSessionsDirectory() (string, error) {
	root, err := ompDirectory(true)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "sessions"), nil
}

func ompDirectory(data bool) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errOMPDirectory
	}
	profile, err := ompProfile()
	if err != nil {
		return "", err
	}
	root := os.Getenv("PI_CONFIG_DIR")
	if root == "" {
		root = ".omp"
	} else if !validOMPConfig(root) {
		return "", errOMPDirectory
	}
	agentRoot := filepath.Join(home, root)
	if profile != "" {
		agentRoot = filepath.Join(agentRoot, "profiles", profile)
	}
	agentRoot = filepath.Join(agentRoot, "agent")
	if custom := os.Getenv("PI_CODING_AGENT_DIR"); profile == "" && custom != "" && filepath.Clean(custom) != agentRoot {
		// Relative paths would select different hosts after changing projects.
		if !safeUninstallPath(custom) {
			return "", errOMPDirectory
		}
		// An explicit default can override PI_PROFILE while its inherited
		// profile directory is still in the environment. OMP ignores it.
		legacy, _ := normalizeOMPProfile(os.Getenv("PI_PROFILE"))
		if legacy == "" || custom != filepath.Join(home, root, "profiles", legacy, "agent") {
			return custom, nil
		}
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); data && xdg != "" && (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
		if !filepath.IsAbs(xdg) {
			return "", errOMPDirectory
		}
		dir := filepath.Join(xdg, "omp")
		if profile != "" {
			dir = filepath.Join(dir, "profiles", profile)
		}
		// OMP switches only after the relevant XDG root has been created.
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", errOMPDirectory
		}
	}
	return agentRoot, nil
}

// A TUI-only extension reports the final session leaf. Its private token is
// sent only over stdin and never becomes part of a run, receipt or diagnostic.
func notifyOMP(ctx context.Context, s Store, api API, payload []byte) error {
	if os.Getenv("MOBTERM_MANAGED_AGENT") == "omp" {
		return nil
	}
	var event struct {
		Version string `json:"runtime_version"`
		Token   string `json:"host_token"`
		Event   string `json:"event"`
		Session string `json:"session_id"`
		Leaf    string `json:"leaf_id"`
	}
	if len(payload) > 4096 || decodeQuickResultObject(payload, &event) != nil || event.Event != "agent_end" ||
		!validConversationID("omp", event.Session) || !validHostTurn(event.Leaf) {
		return errors.New("invalid_activity")
	}
	if err := nativeRuntimeVersionError("omp", event.Version, ""); err != nil {
		return err
	}
	var record nativeHookRecord
	if s.readJSON(nativeRecordName("omp"), &record) != nil || !opaqueID.MatchString(event.Token) ||
		!hmac.Equal([]byte(event.Token), []byte(record.HostToken)) || !nativeHooksInstalled(s, "omp") {
		return errors.New("agent_host_unverified")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	run := digest("omp\x00" + event.Session + "\x00" + event.Leaf)
	return publishTerminalCompletion(ctx, s, api, os.Getppid(), Activity{Agent: "omp", Session: event.Session, Instance: event.Session,
		Run: run, Occurrence: run, State: "turn_completed", Reminder: "turn_completed"})
}
