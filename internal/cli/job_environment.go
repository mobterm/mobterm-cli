package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

var quickEnvironmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func validQuickVariable(name string) bool {
	if !quickEnvironmentName.MatchString(name) {
		return false
	}
	for _, prefix := range []string{"MOBTERM_", "LD_", "DYLD_", "SSH_", "BASH_"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	switch name {
	case "HOME", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "ENV", "ZDOTDIR", "IFS", "SHELLOPTS", "PATH":
		return false
	}
	return true
}

func (q quickStart) validExecution() bool {
	if q.SubmitProtocol == 2 {
		return q.Mode == "" && q.WorkingDirectory == nil && q.LoadLoginEnvironment == nil && q.Environment == nil
	}
	if q.SubmitProtocol != 3 || q.Mode != "foreground" && q.Mode != "background" || q.Mode == "foreground" && q.NotificationAuthority != nil ||
		q.WorkingDirectory == nil || q.LoadLoginEnvironment == nil || q.Environment == nil || len(*q.Environment) > 32 {
		return false
	}
	d := *q.WorkingDirectory
	if len(d) > 1024 || strings.ContainsAny(d, "\x00\r\n") || d != "" && !filepath.IsAbs(d) && !strings.HasPrefix(d, "~/") {
		return false
	}
	total := 0
	for k, v := range *q.Environment {
		total += len(k) + len(v)
		if total > 8192 || !validQuickVariable(k) || strings.IndexByte(v, 0) >= 0 {
			return false
		}
	}
	return true
}

// Transient worker input. Login data stays on the host. Neither the daemon
// environment nor this private pipe is inherited by the command.
type quickLaunch struct {
	User, Home, Shell, Directory string
	Env                          []string
}

func (q quickStart) directory(home string) string {
	d := *q.WorkingDirectory
	if d == "" {
		return home
	}
	if strings.HasPrefix(d, "~/") {
		return home + d[1:]
	}
	return d
}

func prepareQuickLaunch(ctx context.Context, q quickStart) (*quickLaunch, error) {
	account, err := lookupQuickAccount(ctx)
	if err != nil || account.name == "" || !safeUninstallPath(account.home) {
		return nil, errors.New("unsupported_shell")
	}
	return resolveQuickLaunch(ctx, q, account)
}

func resolveQuickLaunch(ctx context.Context, q quickStart, a quickAccount) (*quickLaunch, error) {
	dir := q.directory(a.home)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() || syscall.Access(dir, 1) != nil {
		return nil, errors.New("working_directory_unavailable")
	}
	env := map[string]string{"HOME": a.home, "USER": a.name, "LOGNAME": a.name, "SHELL": a.shell, "PATH": "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"}
	probe, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	if *q.LoadLoginEnvironment {
		vars, err := probeQuickEnvironment(probe, a.shell, dir, env, true)
		if err != nil {
			return nil, err
		}
		maps.Copy(env, vars)
	}
	maps.Copy(env, *q.Environment)
	// A noninteractive zsh may also read .zshenv. Refuse banner pollution,
	// directory changes or a different executable search order.
	if filepath.Base(a.shell) == "zsh" {
		vars, err := probeQuickEnvironment(probe, a.shell, dir, env, false)
		if err != nil || !slices.Equal(quickLookupOrder(env["PATH"]), quickLookupOrder(vars["PATH"])) {
			return nil, errQuickEnvironment
		}
	}
	return &quickLaunch{a.name, a.home, a.shell, dir, quickEnvList(env)}, nil
}

func quickEnvList(env map[string]string) []string {
	var values []string
	for _, name := range slices.Sorted(maps.Keys(env)) {
		values = append(values, name+"="+env[name])
	}
	return values
}

func quickLookupOrder(path string) []string {
	var order []string
	seen := make(map[string]bool)
	for _, item := range strings.Split(path, ":") {
		if item == "" {
			item = "."
		}
		if !seen[item] {
			order = append(order, item)
			seen[item] = true
		}
	}
	return order
}

var errQuickEnvironment = errors.New("shell_environment_failed")

// A separate /bin/sh sees only exported values. Generate the probe exclusively
// from the fixed allowlist. Never print the account's entire environment.
func probeQuickEnvironment(ctx context.Context, shell, dir string, env map[string]string, login bool) (map[string]string, error) {
	names := strings.Fields(`PATH LANG LANGUAGE LC_ALL LC_CTYPE LC_COLLATE LC_MESSAGES LC_MONETARY LC_NUMERIC LC_TIME TZ
 NVM_DIR NVM_BIN NVM_INC FNM_DIR FNM_MULTISHELL_PATH VOLTA_HOME PYENV_ROOT PYENV_VERSION VIRTUAL_ENV CONDA_PREFIX CONDA_DEFAULT_ENV
 ASDF_DIR ASDF_DATA_DIR MISE_DATA_DIR MISE_CONFIG_DIR MISE_CACHE_DIR MISE_ENV
 GOROOT GOPATH GOBIN CARGO_HOME RUSTUP_HOME JAVA_HOME SDKMAN_DIR PNPM_HOME BUN_INSTALL DENO_INSTALL
 HOMEBREW_PREFIX HOMEBREW_CELLAR HOMEBREW_REPOSITORY XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME`)
	var script strings.Builder
	script.WriteString(`[ -z "${BASH_ENV-}" ] && [ -z "${ENV-}" ] || exit 47
command printf '\000%s\000' "$1"
`)
	for _, name := range names {
		fmt.Fprintf(&script, `if [ "${%[1]s+x}" = x ]; then command printf '%%s\000' "%[1]s=$%[1]s"; fi
`, name)
	}
	script.WriteString(`command printf '%s\000' "$1"`)
	token := randomID()
	flag := "-c"
	if login {
		flag = "-lic"
	}
	// Avoid reading aliases, functions or startup text as protocol fields.
	driver := `[ . -ef "$3" ] || exit 47
 exec /bin/sh -c "$1" mobterm-environment "$2"`
	c := exec.CommandContext(ctx, shell, flag, driver, filepath.Base(shell), script.String(), token, dir)
	c.Dir = dir
	c.Env = quickEnvList(env)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.WaitDelay = 200 * time.Millisecond
	out, diag := &limitBuffer{limit: 64 << 10}, &limitBuffer{limit: 16 << 10}
	c.Stdout = out
	c.Stderr = diag
	if c.Run() != nil || out.exceeded || diag.exceeded || ctx.Err() != nil || !utf8.Valid(out.Bytes()) {
		return nil, errQuickEnvironment
	}
	body, found := strings.CutPrefix(out.String(), "\x00"+token+"\x00")
	if login {
		_, body, found = strings.Cut(out.String(), "\x00"+token+"\x00")
	} else if diag.Len() != 0 {
		return nil, errQuickEnvironment
	}
	if !found || !strings.HasSuffix(body, token+"\x00") {
		return nil, errQuickEnvironment
	}
	fields := strings.Split(strings.TrimSuffix(body, token+"\x00"), "\x00")
	values := map[string]string{}
	for _, field := range fields[:len(fields)-1] {
		k, v, ok := strings.Cut(field, "=")
		_, already := values[k]
		if !ok || already || !slices.Contains(names, k) {
			return nil, errQuickEnvironment
		}
		values[k] = v
	}
	if values["PATH"] == "" || fields[len(fields)-1] != "" {
		return nil, errQuickEnvironment
	}
	return values, nil
}
