package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Nathanael-Huaman/odd-agy/internal/config"
	"github.com/Nathanael-Huaman/odd-agy/internal/hooks"
	"github.com/Nathanael-Huaman/odd-agy/internal/installer"
	"github.com/Nathanael-Huaman/odd-agy/internal/llm"
	"github.com/Nathanael-Huaman/odd-agy/internal/mcp"
	"github.com/Nathanael-Huaman/odd-agy/internal/sidebar"
	"github.com/Nathanael-Huaman/odd-agy/internal/statusline"
	"github.com/Nathanael-Huaman/odd-agy/internal/tui"
	"github.com/Nathanael-Huaman/odd-agy/internal/upstream"
	"github.com/Nathanael-Huaman/odd-agy/internal/version"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

var (
	runTUI            = tui.Run
	runSidebarTUI     = sidebar.Run
	fetchSidebarUsage = sidebar.DefaultFetchAgyUsage
	lookPath          = exec.LookPath
	runExternalCmd = func(dir string, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) int {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code := exitErr.ExitCode()
				if code < 0 {
					fmt.Fprintf(stderr, "odd-agy: %s terminated by signal: %v\n", name, err)
					return exitError
				}
				return code
			}
			fmt.Fprintf(stderr, "odd-agy launch: %v\n", err)
			return exitError
		}
		return exitOK
	}
)

// Run executes the CLI using os.Stdin as standard input.
func Run(args []string, stdout, stderr io.Writer, cwd string) int {
	return RunWithIO(args, os.Stdin, stdout, stderr, cwd)
}

// RunWithIO executes the CLI with explicit stdin/stdout/stderr streams.
func RunWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	pos, targetCwd, err := extractCwdFlag(args, cwd)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy: %v\n", err)
		return exitUsage
	}

	if len(pos) == 0 {
		if err := runTUI(targetCwd); err != nil {
			fmt.Fprintf(stderr, "odd-agy ui: %v\n", err)
			return exitError
		}
		return exitOK
	}

	cmd := pos[0]
	rest := pos[1:]

	switch cmd {
	case "--version", "-v", "version":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "odd-agy %s: unexpected arguments %v\n", cmd, rest)
			return exitUsage
		}
		fmt.Fprintf(stdout, "odd-agy %s (%s)\n", version.Version, version.Repo)
		return exitOK
	case "--help", "-h", "help":
		printHelp(stdout)
		return exitOK
	case "ui":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "odd-agy ui: unexpected arguments %v\n", rest)
			return exitUsage
		}
		if err := runTUI(targetCwd); err != nil {
			fmt.Fprintf(stderr, "odd-agy ui: %v\n", err)
			return exitError
		}
		return exitOK
	case "init":
		return runInit(rest, stdout, stderr, targetCwd)
	case "sync":
		return runSync(rest, stdout, stderr, targetCwd)
	case "doctor":
		return runDoctor(rest, stdout, stderr, targetCwd)
	case "uninstall":
		return runUninstall(rest, stdout, stderr, targetCwd)
	case "launch":
		return runLaunch(rest, stdin, stdout, stderr, targetCwd)
	case "permissions":
		return runPermissions(rest, stdout, stderr)
	case "hook":
		return runHook(rest, stdin, stdout, stderr)
	case "mcp":
		return runMCP(rest, stdin, stdout, stderr, targetCwd)
	case "mode":
		return runMode(rest, stdout, stderr, targetCwd)
	case "rdd":
		return runRDD(rest, stdout, stderr, targetCwd)
	case "profile":
		return runProfile(rest, stdout, stderr, targetCwd)
	case "upstream":
		return runUpstream(rest, stdout, stderr, targetCwd)
	case "statusline":
		return runStatusline(rest, stdin, stdout, stderr, targetCwd)
	case "sidebar":
		return runSidebar(rest, stdout, stderr, targetCwd)
	default:
		fmt.Fprintf(stderr, "odd-agy: unknown command %q (run 'odd-agy --help' for usage)\n", cmd)
		return exitUsage
	}
}

func extractCwdFlag(args []string, defaultCwd string) ([]string, string, error) {
	cwd := defaultCwd
	pos := make([]string, 0, len(args))
	explicit := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if arg == "--cwd" {
			if i+1 >= len(args) {
				return nil, "", fmt.Errorf("--cwd requires a directory argument")
			}
			cwd = args[i+1]
			explicit = true
			i++
			continue
		}
		if strings.HasPrefix(arg, "--cwd=") {
			cwd = strings.TrimPrefix(arg, "--cwd=")
			if cwd == "" {
				return nil, "", fmt.Errorf("--cwd requires a non-empty directory")
			}
			explicit = true
			continue
		}
		pos = append(pos, arg)
	}

	if explicit {
		info, err := os.Stat(cwd)
		if err != nil {
			return nil, "", fmt.Errorf("invalid --cwd %q: %w", cwd, err)
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("invalid --cwd %q: not a directory", cwd)
		}
	}
	return pos, cwd, nil
}

func parseValueFlag(args []string, idx int, name string) (string, int, bool, error) {
	arg := args[idx]
	if arg == name {
		if idx+1 >= len(args) {
			return "", idx, true, fmt.Errorf("%s requires a value", name)
		}
		return args[idx+1], idx + 1, true, nil
	}
	prefix := name + "="
	if strings.HasPrefix(arg, prefix) {
		return strings.TrimPrefix(arg, prefix), idx, true, nil
	}
	return "", idx, false, nil
}

func runInit(args []string, stdout, stderr io.Writer, cwd string) int {
	var opts installer.InitOptions
	allowMCP := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--force" {
			opts.Force = true
			continue
		}
		if arg == "--allow-mcp" {
			allowMCP = true
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--mode"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy init: %v\n", err)
				return exitUsage
			}
			opts.InstallMode = val
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--delegation"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy init: %v\n", err)
				return exitUsage
			}
			opts.DelegationMode = val
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--profile"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy init: %v\n", err)
				return exitUsage
			}
			opts.Profile = val
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--binary"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy init: %v\n", err)
				return exitUsage
			}
			opts.BinaryCommand = val
			i = nextIdx
			continue
		}
		fmt.Fprintf(stderr, "odd-agy init: unknown or unexpected argument %q\n", arg)
		return exitUsage
	}

	opts.AllowGlobalMCP = allowMCP
	res, err := installer.Init(cwd, opts)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy init: %v\n", err)
		return exitError
	}
	if allowMCP {
		fmt.Fprintf(stdout, "initialized %d asset(s) under .agents/ (manifest=%s preservedConfig=%t engramMCP=%t globalMCP=enabled settings=%s appConfig=%s mcpConfig=%s)\n",
			len(res.InstalledFiles), res.ManifestPath, res.PreservedConfig, res.AddedEngramMCP, res.GlobalSettingsPath, res.GlobalAppConfigPath, res.GlobalMCPConfigPath)
		printEngramPluginWarning(stdout, res.EngramPluginCollisions, res.GlobalEngramMCPRegistered)
		return exitOK
	}
	fmt.Fprintf(stdout, "initialized %d asset(s) under .agents/ (manifest=%s preservedConfig=%t engramMCP=%t)\n",
		len(res.InstalledFiles), res.ManifestPath, res.PreservedConfig, res.AddedEngramMCP)
	return exitOK
}

func runSync(args []string, stdout, stderr io.Writer, cwd string) int {
	var opts installer.SyncOptions
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--force" {
			opts.Force = true
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--binary"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy sync: %v\n", err)
				return exitUsage
			}
			opts.BinaryCommand = val
			i = nextIdx
			continue
		}
		fmt.Fprintf(stderr, "odd-agy sync: unknown or unexpected argument %q\n", arg)
		return exitUsage
	}

	res, err := installer.Sync(cwd, opts)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy sync: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "sync complete: %d created, %d updated, %d unchanged, %d removed, %d backed up\n",
		len(res.Created), len(res.Updated), len(res.Unchanged), len(res.Removed), len(res.BackedUp))
	return exitOK
}

func runDoctor(args []string, stdout, stderr io.Writer, cwd string) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "odd-agy doctor: unexpected arguments %v\n", args)
		return exitUsage
	}
	report, err := installer.Doctor(cwd, installer.DoctorOptions{})
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy doctor: %v\n", err)
		return exitError
	}
	for _, c := range report.Checks {
		fmt.Fprintf(stdout, "%-6s %-20s %s\n", "["+c.Status+"]", c.Name, c.Detail)
	}
	if report.HasFailures() {
		return exitError
	}
	return exitOK
}

func runUninstall(args []string, stdout, stderr io.Writer, cwd string) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "odd-agy uninstall: unexpected arguments %v\n", args)
		return exitUsage
	}
	res, err := installer.Uninstall(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy uninstall: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "uninstall complete: %d removed, %d updated, %d preserved\n",
		len(res.Removed), len(res.Updated), len(res.Preserved))
	return exitOK
}

func runLaunch(args []string, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	agentName := "odd-orchestrator"
	agentExplicit := false
	noAgent := false
	var extraArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			extraArgs = append(extraArgs, args[i+1:]...)
			break
		}
		if arg == "--no-agent" {
			noAgent = true
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--agent"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy launch: %v\n", err)
				return exitUsage
			}
			if strings.TrimSpace(val) == "" {
				fmt.Fprintf(stderr, "odd-agy launch: --agent requires a non-empty name\n")
				return exitUsage
			}
			agentName = val
			agentExplicit = true
			i = nextIdx
			continue
		}
		fmt.Fprintf(stderr, "odd-agy launch: unknown or unexpected argument %q (pass extra agy args after '--')\n", arg)
		return exitUsage
	}

	if noAgent && agentExplicit {
		fmt.Fprintf(stderr, "odd-agy launch: --agent and --no-agent cannot be used together\n")
		return exitUsage
	}

	settingsPath := installer.SessionSettingsPath(cwd)
	info, err := os.Stat(settingsPath)
	if err != nil || info.IsDir() {
		fmt.Fprintf(stderr, "odd-agy launch: missing %s (run 'odd-agy init' first)\n", installer.SessionSettingsRelPath)
		return exitError
	}
	absSettings, err := filepath.Abs(settingsPath)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy launch: resolve settings path: %v\n", err)
		return exitError
	}

	agyBin, err := lookPath("agy")
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy launch: agy binary not found on PATH: %v\n", err)
		return exitError
	}

	var orchestratorModel string
	var orchestratorEffort string
	if _, err := os.Stat(config.ProfilesPath(cwd)); err == nil {
		profs, err := config.LoadProfiles(cwd)
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy launch: %v\n", err)
			return exitError
		}
		if prof, ok := profs.Profiles[profs.ActiveProfile]; ok {
			if !noAgent && agentName == "odd-orchestrator" && (!hasCLIFlag(extraArgs, "--model") || !hasCLIFlag(extraArgs, "--effort")) {
				ra := prof.Roles[config.RoleOrchestrator]
				if ra.Runtime == config.RuntimeAgyNative {
					model := strings.TrimSpace(ra.Model)
					if !hasCLIFlag(extraArgs, "--model") && model != "" && model != "inherit" {
						orchestratorModel = model
					}
					if effort := strings.TrimSpace(ra.Effort); !hasCLIFlag(extraArgs, "--effort") && effort != "" && !modelHasEffortSuffix(model) {
						orchestratorEffort = effort
					}
				}
			}
			if profileUsesExternalMCP(prof) {
				if reg, _, err := installer.GlobalMCPServerRegistered(""); err != nil || !reg {
					fmt.Fprintf(stderr, "note: active profile %q uses external-mcp roles, but \"odd-agy\" is not registered in ~/.gemini/config/mcp_config.json. Run \"odd-agy permissions enable\" or \"agy mcp add odd-agy odd-agy mcp\" first.\n", profs.ActiveProfile)
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "odd-agy launch: stat profiles: %v\n", err)
		return exitError
	}

	agyArgs := make([]string, 0, 8+len(extraArgs))
	if !noAgent {
		agyArgs = append(agyArgs, "--agent", agentName)
		if orchestratorModel != "" {
			agyArgs = append(agyArgs, "--model", orchestratorModel)
		}
		if orchestratorEffort != "" {
			agyArgs = append(agyArgs, "--effort", orchestratorEffort)
		}
	}
	agyArgs = append(agyArgs, "--settings", absSettings)
	agyArgs = append(agyArgs, extraArgs...)

	return runExternalCmd(cwd, stdin, stdout, stderr, agyBin, agyArgs...)
}

func hasCLIFlag(args []string, flagName string) bool {
	prefix := flagName + "="
	for _, a := range args {
		if a == flagName || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func modelHasEffortSuffix(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, suffix := range []string{"-low", "-medium", "-high", "-xhigh", "-max"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func profileUsesExternalMCP(prof config.ProfileConfig) bool {
	for _, route := range prof.Roles {
		if route.Runtime == config.RuntimeExternalMCP {
			return true
		}
	}
	return false
}

func runPermissions(args []string, stdout, stderr io.Writer) int {
	var pos []string
	var binaryPath string
	hasBinaryFlag := false

	for i := 0; i < len(args); i++ {
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--binary"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy permissions: %v\n", err)
				return exitUsage
			}
			binaryPath = val
			hasBinaryFlag = true
			i = nextIdx
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			fmt.Fprintf(stderr, "odd-agy permissions: unknown flag %q\n", args[i])
			return exitUsage
		}
		pos = append(pos, args[i])
	}

	sub := "status"
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "odd-agy permissions: expected at most 1 subcommand, got %d\n", len(pos))
		return exitUsage
	}
	if len(pos) == 1 {
		sub = pos[0]
	}

	if hasBinaryFlag && sub != "enable" && sub != "allow-mcp" {
		fmt.Fprintf(stderr, "odd-agy permissions %s: --binary is only valid with \"enable\" or \"allow-mcp\"\n", sub)
		return exitUsage
	}

	switch sub {
	case "status":
		enabled, err := installer.CheckGlobalMCPPermissions("")
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions status: %v\n", err)
			return exitError
		}
		appEnabled, err := installer.CheckGlobalAppMCPPermissions("")
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions status: %v\n", err)
			return exitError
		}
		registered, regCmd, err := installer.GlobalMCPServerRegistered("")
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions status: %v\n", err)
			return exitError
		}
		engramPresent, engramReg, engramCmd, engramManaged, err := installer.GlobalEngramMCPStatus("")
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions status: %v\n", err)
			return exitError
		}
		permState := "disabled"
		if enabled {
			permState = "enabled"
		}
		appPermState := "disabled"
		if appEnabled {
			appPermState = "enabled"
		}
		regState := "unregistered"
		if registered {
			regState = fmt.Sprintf("registered command=%s", regCmd)
		}
		engramState := "unregistered"
		if engramReg {
			ownership := "user-owned"
			if engramManaged {
				ownership = "managed"
			}
			engramState = fmt.Sprintf("registered command=%s (%s)", engramCmd, ownership)
		} else if engramPresent {
			ownership := "user-owned"
			if engramManaged {
				ownership = "managed"
			}
			engramState = fmt.Sprintf("disabled (%s)", ownership)
		}
		fmt.Fprintf(stdout, "global CLI MCP permissions: %s (%s)\n", permState, installer.GlobalSettingsPath(""))
		fmt.Fprintf(stdout, "global Desktop App MCP permissions: %s (%s)\n", appPermState, installer.GlobalAppConfigPath(""))
		fmt.Fprintf(stdout, "global MCP registration: %s (%s)\n", regState, installer.GlobalMCPConfigPath(""))
		fmt.Fprintf(stdout, "global Engram MCP registration: %s (%s)\n", engramState, installer.GlobalMCPConfigPath(""))
		homeDir, _ := os.UserHomeDir()
		collisions, pluginErr := installer.DetectEngramMCPPlugins(homeDir)
		printEngramPluginWarning(stdout, collisions, engramReg)
		if pluginErr != nil {
			fmt.Fprintf(stderr, "warning: could not inspect all ~/.gemini/*/plugins entries for Engram MCP plugins: %v\n", pluginErr)
		}
		return exitOK

	case "enable", "allow-mcp":
		resolvedBin := installer.ResolveBinaryPath(binaryPath)
		permRes, regRes, err := installer.EnableGlobalMCPWithOptions("", resolvedBin, installer.GlobalMCPOptions{
			LookPath: lookPath,
		})
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions %s: %v\n", sub, err)
			return exitError
		}
		fmt.Fprintf(stdout, "global MCP permissions enabled (settings=%s changed=%t", permRes.SettingsPath, permRes.Changed)
		if permRes.BackupPath != "" {
			fmt.Fprintf(stdout, " backup=%s", permRes.BackupPath)
		}
		fmt.Fprintf(stdout, "; appConfig=%s appChanged=%t", permRes.AppConfigPath, permRes.AppChanged)
		if permRes.AppBackupPath != "" {
			fmt.Fprintf(stdout, " appBackup=%s", permRes.AppBackupPath)
		}
		fmt.Fprintf(stdout, "; mcpConfig=%s command=%s engramRegistered=%t changed=%t", regRes.ConfigPath, regRes.Command, regRes.EngramRegistered, regRes.Changed)
		if regRes.BackupPath != "" {
			fmt.Fprintf(stdout, " mcpBackup=%s", regRes.BackupPath)
		}
		fmt.Fprintln(stdout, ")")
		printEngramPluginWarning(stdout, regRes.EngramPluginCollisions, regRes.EngramRegistered)
		return exitOK

	case "disable", "revoke-mcp":
		permRes, regRes, err := installer.DisableGlobalMCP("")
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy permissions %s: %v\n", sub, err)
			return exitError
		}
		fmt.Fprintf(stdout, "global MCP permissions revoked (settings=%s changed=%t", permRes.SettingsPath, permRes.Changed)
		if permRes.BackupPath != "" {
			fmt.Fprintf(stdout, " backup=%s", permRes.BackupPath)
		}
		fmt.Fprintf(stdout, "; appConfig=%s appChanged=%t", permRes.AppConfigPath, permRes.AppChanged)
		if permRes.AppBackupPath != "" {
			fmt.Fprintf(stdout, " appBackup=%s", permRes.AppBackupPath)
		}
		fmt.Fprintf(stdout, "; mcpConfig=%s changed=%t", regRes.ConfigPath, regRes.Changed)
		if regRes.BackupPath != "" {
			fmt.Fprintf(stdout, " mcpBackup=%s", regRes.BackupPath)
		}
		fmt.Fprintln(stdout, ")")
		return exitOK

	default:
		fmt.Fprintf(stderr, "odd-agy permissions: invalid subcommand %q (expected \"status\", \"enable\", \"disable\", \"allow-mcp\", or \"revoke-mcp\")\n", sub)
		return exitUsage
	}
}

func printEngramPluginWarning(w io.Writer, plugins []installer.EngramMCPPlugin, engramActive bool) {
	if len(plugins) == 0 {
		return
	}
	summary := installer.FormatEngramMCPPlugins(plugins)
	if engramActive {
		fmt.Fprintf(w, "warning: duplicate Engram MCP plugin(s) detected: %s (remove the duplicate plugin directory so Antigravity only runs engram from ~/.gemini/config/mcp_config.json)\n", summary)
		return
	}
	fmt.Fprintf(w, "warning: pre-existing Engram MCP plugin(s) detected: %s (will duplicate engram once global MCP is enabled; remove the plugin directory if you only want odd-agy-managed engram)\n", summary)
}

func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintf(stderr, "odd-agy hook: expected <SessionStart|PreToolUse|PostToolUse|PreInvocation|Stop>\n")
		return exitUsage
	}
	if err := hooks.Dispatch(args[0], stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "odd-agy hook %s: %v\n", args[0], err)
		if strings.Contains(err.Error(), "unknown hook event") {
			return exitUsage
		}
		return exitError
	}
	return exitOK
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "odd-agy mcp: unexpected arguments %v\n", args)
		return exitUsage
	}
	srv := mcp.NewServer(mcp.ServerConfig{Workspace: cwd})
	if err := srv.Serve(context.Background(), stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "odd-agy mcp: %v\n", err)
		return exitError
	}
	return exitOK
}

func runMode(args []string, stdout, stderr io.Writer, cwd string) int {
	sub := "status"
	if len(args) > 1 {
		fmt.Fprintf(stderr, "odd-agy mode: expected at most 1 argument, got %d\n", len(args))
		return exitUsage
	}
	if len(args) == 1 {
		sub = args[0]
	}

	cfg, err := config.LoadConfig(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy mode: %v\n", err)
		return exitError
	}

	switch sub {
	case "status":
		fmt.Fprintf(stdout, "delegationMode: %s\n", cfg.DelegationMode)
		return exitOK
	case config.DelegationModeFull, config.DelegationModeOrganic:
		cfg.DelegationMode = sub
		if err := config.SaveConfig(cwd, cfg); err != nil {
			fmt.Fprintf(stderr, "odd-agy mode: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "delegationMode set to %s (%s)\n", cfg.DelegationMode, config.ConfigPath(cwd))
		return exitOK
	default:
		fmt.Fprintf(stderr, "odd-agy mode: invalid mode %q (expected %q, %q, or \"status\")\n", sub, config.DelegationModeFull, config.DelegationModeOrganic)
		return exitUsage
	}
}

func runRDD(args []string, stdout, stderr io.Writer, cwd string) int {
	sub := "status"
	if len(args) > 1 {
		fmt.Fprintf(stderr, "odd-agy rdd: expected at most 1 argument, got %d\n", len(args))
		return exitUsage
	}
	if len(args) == 1 {
		sub = args[0]
	}

	cfg, err := config.LoadConfig(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy rdd: %v\n", err)
		return exitError
	}

	switch sub {
	case "status":
		state := "disabled"
		if cfg.RDDEnabled {
			state = "enabled"
		}
		fmt.Fprintf(stdout, "rdd: %s\n", state)
		return exitOK
	case "enable":
		cfg.RDDEnabled = true
		if err := config.SaveConfig(cwd, cfg); err != nil {
			fmt.Fprintf(stderr, "odd-agy rdd: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "rdd enabled (%s)\n", config.ConfigPath(cwd))
		return exitOK
	case "disable":
		cfg.RDDEnabled = false
		if err := config.SaveConfig(cwd, cfg); err != nil {
			fmt.Fprintf(stderr, "odd-agy rdd: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "rdd disabled (%s)\n", config.ConfigPath(cwd))
		return exitOK
	default:
		fmt.Fprintf(stderr, "odd-agy rdd: invalid subcommand %q (expected \"status\", \"enable\", or \"disable\")\n", sub)
		return exitUsage
	}
}

func runProfile(args []string, stdout, stderr io.Writer, cwd string) int {
	sub := "list"
	var rest []string
	if len(args) > 0 {
		sub = args[0]
		rest = args[1:]
	}

	cfg, err := config.LoadProfiles(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "odd-agy profile: %v\n", err)
		return exitError
	}

	switch sub {
	case "list":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "odd-agy profile list: unexpected arguments %v\n", rest)
			return exitUsage
		}
		names := make([]string, 0, len(cfg.Profiles))
		for name := range cfg.Profiles {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			marker := " "
			if name == cfg.ActiveProfile {
				marker = "*"
			}
			desc := cfg.Profiles[name].Description
			if desc != "" {
				fmt.Fprintf(stdout, "%s %s - %s\n", marker, name, desc)
			} else {
				fmt.Fprintf(stdout, "%s %s\n", marker, name)
			}
		}
		return exitOK

	case "show":
		if len(rest) > 1 {
			fmt.Fprintf(stderr, "odd-agy profile show: expected at most 1 profile name\n")
			return exitUsage
		}
		target := cfg.ActiveProfile
		if len(rest) == 1 {
			target = rest[0]
		}
		prof, ok := cfg.Profiles[target]
		if !ok {
			fmt.Fprintf(stderr, "odd-agy profile show: unknown profile %q\n", target)
			return exitUsage
		}
		activeLabel := ""
		if target == cfg.ActiveProfile {
			activeLabel = " (active)"
		}
		fmt.Fprintf(stdout, "Profile: %s%s\n", target, activeLabel)
		if prof.Description != "" {
			fmt.Fprintf(stdout, "Description: %s\n", prof.Description)
		}
		for _, role := range config.AllRoles {
			route := prof.Roles[role]
			if route.Provider != "" {
				fmt.Fprintf(stdout, "  %-20s runtime=%s provider=%s model=%s", role, route.Runtime, route.Provider, route.Model)
			} else {
				fmt.Fprintf(stdout, "  %-20s runtime=%s model=%s", role, route.Runtime, route.Model)
			}
			if route.Effort != "" {
				fmt.Fprintf(stdout, " effort=%s", route.Effort)
			}
			if len(route.Fallback) > 0 {
				fb := route.Fallback[0]
				if fb.Provider != "" {
					fmt.Fprintf(stdout, " fallback=%s/%s:%s", fb.Runtime, fb.Provider, fb.Model)
				} else {
					fmt.Fprintf(stdout, " fallback=%s:%s", fb.Runtime, fb.Model)
				}
			}
			fmt.Fprintln(stdout)
		}
		return exitOK

	case "use":
		if len(rest) != 1 {
			fmt.Fprintf(stderr, "odd-agy profile use: expected exactly 1 profile name\n")
			return exitUsage
		}
		name := rest[0]
		if _, ok := cfg.Profiles[name]; !ok {
			fmt.Fprintf(stderr, "odd-agy profile use: unknown profile %q\n", name)
			return exitUsage
		}
		cfg.ActiveProfile = name
		if err := config.ValidateProfiles(cfg); err != nil {
			fmt.Fprintf(stderr, "odd-agy profile use: %v\n", err)
			return exitError
		}
		if _, err := installer.ApplyProfileModels(cwd, cfg); err != nil {
			fmt.Fprintf(stderr, "odd-agy profile use: %v\n", err)
			return exitError
		}
		if err := config.SaveProfiles(cwd, cfg); err != nil {
			_, _ = installer.ApplyActiveProfileModels(cwd)
			fmt.Fprintf(stderr, "odd-agy profile use: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "active profile set to %s (%s)\n", name, config.ProfilesPath(cwd))
		return exitOK

	case "providers":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "odd-agy profile providers: unexpected arguments %v\n", rest)
			return exitUsage
		}
		names := make([]string, 0, len(cfg.Providers))
		for name := range cfg.Providers {
			names = append(names, name)
		}
		sort.Strings(names)
		lookupEnv := config.NewSecretsLookupEnv("", os.LookupEnv)
		hasInvalid := false
		for _, name := range names {
			p := cfg.Providers[name]
			ep, err := config.ResolveProviderEndpoint(p, lookupEnv)
			if err != nil {
				hasInvalid = true
				fmt.Fprintf(stdout, "%-18s invalid (%s)\n", name, sanitizeProviderErr(p, err))
				continue
			}
			keyStatus := ep.KeySource
			if keyStatus == "env" {
				if _, src := config.LookupSecret("", p.APIKeyEnv, os.Getenv); src == "stored" {
					keyStatus = "stored"
				}
			}
			fmt.Fprintf(stdout, "%-18s url=%s compat=%s keyEnv=%s keyStatus=%s defaultModel=%s\n",
				name, llm.RedactURL(ep.BaseURL), ep.Compatibility, p.APIKeyEnv, keyStatus, p.DefaultModel)
		}
		if hasInvalid {
			return exitError
		}
		return exitOK

	case "test":
		if len(rest) != 1 {
			fmt.Fprintf(stderr, "odd-agy profile test: expected exactly 1 provider name\n")
			return exitUsage
		}
		name := rest[0]
		prov, ok := cfg.Providers[name]
		if !ok {
			fmt.Fprintf(stderr, "odd-agy profile test: unknown provider %q\n", name)
			return exitUsage
		}
		lookupEnv := config.NewSecretsLookupEnv("", os.LookupEnv)
		res := llm.ProbeProvider(context.Background(), name, prov, lookupEnv)
		if res.KeySource == "env" {
			if _, src := config.LookupSecret("", prov.APIKeyEnv, os.Getenv); src == "stored" {
				res.KeySource = "stored"
			}
		}
		if res.Error != "" {
			fmt.Fprintf(stdout, "provider=%s reachable=%t status=%d latency=%dms url=%s keySource=%s error=%s\n",
				res.Provider, res.Reachable, res.StatusCode, res.LatencyMS, res.RedactedURL, res.KeySource, res.Error)
		} else {
			fmt.Fprintf(stdout, "provider=%s reachable=%t status=%d latency=%dms url=%s keySource=%s\n",
				res.Provider, res.Reachable, res.StatusCode, res.LatencyMS, res.RedactedURL, res.KeySource)
		}
		if !res.Reachable {
			return exitError
		}
		return exitOK

	default:
		fmt.Fprintf(stderr, "odd-agy profile: unknown subcommand %q (expected \"list\", \"show\", \"use\", \"providers\", or \"test\")\n", sub)
		return exitUsage
	}
}

func runUpstream(args []string, stdout, stderr io.Writer, cwd string) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "odd-agy upstream: expected subcommand \"check\" or \"sync\"\n")
		return exitUsage
	}
	sub := args[0]
	rest := args[1:]

	lockPath := filepath.Join(cwd, "upstream", "upstream.lock.json")
	var sourceDir, ref string

	for i := 0; i < len(rest); i++ {
		if val, nextIdx, matched, err := parseValueFlag(rest, i, "--lock"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy upstream %s: %v\n", sub, err)
				return exitUsage
			}
			if filepath.IsAbs(val) {
				lockPath = val
			} else {
				lockPath = filepath.Join(cwd, val)
			}
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(rest, i, "--source-dir"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy upstream %s: %v\n", sub, err)
				return exitUsage
			}
			if filepath.IsAbs(val) {
				sourceDir = val
			} else {
				sourceDir = filepath.Join(cwd, val)
			}
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(rest, i, "--ref"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy upstream %s: %v\n", sub, err)
				return exitUsage
			}
			ref = val
			i = nextIdx
			continue
		}
		fmt.Fprintf(stderr, "odd-agy upstream %s: unknown or unexpected argument %q\n", sub, rest[i])
		return exitUsage
	}

	switch sub {
	case "check":
		rep, err := upstream.Check(context.Background(), lockPath, upstream.CheckOptions{
			SourceDir: sourceDir,
			Ref:       ref,
		})
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy upstream check: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "Upstream check (%s) lock=%s\n", rep.Source, rep.LockPath)
		printUpstreamGroup(stdout, "prompts-and-skills", rep.PromptsAndSkills)
		printUpstreamGroup(stdout, "enforcement-code", rep.EnforcementCode)
		fmt.Fprintf(stdout, "summary: %d unchanged, %d changed, %d missing\n",
			rep.UnchangedCount, rep.ChangedCount, rep.MissingCount)
		if rep.ChangedCount > 0 || rep.MissingCount > 0 {
			return exitError
		}
		return exitOK

	case "sync":
		rep, err := upstream.Sync(context.Background(), lockPath, upstream.SyncOptions{
			SourceDir: sourceDir,
			Ref:       ref,
		})
		if err != nil {
			fmt.Fprintf(stderr, "odd-agy upstream sync: %v\n", err)
			return exitError
		}
		fmt.Fprintf(stdout, "upstream sync complete: %d updated, %d unchanged, validated=%t (%s)\n",
			rep.UpdatedCount, rep.UnchangedCount, rep.Validated, rep.LockPath)
		return exitOK

	default:
		fmt.Fprintf(stderr, "odd-agy upstream: unknown subcommand %q (expected \"check\" or \"sync\")\n", sub)
		return exitUsage
	}
}

func printUpstreamGroup(w io.Writer, label string, entries []upstream.EntryResult) {
	fmt.Fprintf(w, "[%s]\n", label)
	for _, e := range entries {
		detail := e.Path
		if len(e.ChangedFiles) > 0 || len(e.MissingFiles) > 0 {
			detail = fmt.Sprintf("%s (changed=%v missing=%v)", e.Path, e.ChangedFiles, e.MissingFiles)
		}
		fmt.Fprintf(w, "  %-10s %s:%s\n", "["+e.Status+"]", e.Repo, detail)
	}
}

func runStatusline(args []string, stdin io.Reader, stdout, stderr io.Writer, cwd string) int {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub := args[0]
		rest := args[1:]
		switch sub {
		case "enable":
			var opts installer.StatuslineEnableOptions
			for _, arg := range rest {
				switch arg {
				case "--force":
					opts.Force = true
				case "--with-title":
					opts.WithTitle = true
				case "--replace-default":
					opts.ReplaceDefault = true
				default:
					fmt.Fprintf(stderr, "odd-agy statusline enable: unknown or unexpected argument %q\n", arg)
					return exitUsage
				}
			}
			st, err := installer.EnableStatusline("", opts)
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy statusline enable: %s\n", installer.SanitizeDisplay(err.Error()))
				return exitError
			}
			fmt.Fprintf(stdout, "statusline enabled (settings=%s stack_with_default=%t withTitle=%t",
				installer.SanitizeDisplay(st.SettingsPath), st.StackWithDefault, st.TitleManagedByOddAgy && st.TitleEnabled)
			if st.BackupPath != "" {
				fmt.Fprintf(stdout, " backup=%s", installer.SanitizeDisplay(st.BackupPath))
			}
			fmt.Fprintln(stdout, ")")
			return exitOK

		case "disable":
			var opts installer.StatuslineDisableOptions
			for _, arg := range rest {
				switch arg {
				case "--force":
					opts.Force = true
				case "--with-title":
					opts.WithTitle = true
				default:
					fmt.Fprintf(stderr, "odd-agy statusline disable: unknown or unexpected argument %q\n", arg)
					return exitUsage
				}
			}
			st, err := installer.DisableStatusline("", opts)
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy statusline disable: %s\n", installer.SanitizeDisplay(err.Error()))
				return exitError
			}
			fmt.Fprintf(stdout, "statusline disabled (settings=%s", installer.SanitizeDisplay(st.SettingsPath))
			if st.BackupPath != "" {
				fmt.Fprintf(stdout, " backup=%s", installer.SanitizeDisplay(st.BackupPath))
			}
			fmt.Fprintln(stdout, ")")
			return exitOK

		case "status":
			if len(rest) > 0 {
				fmt.Fprintf(stderr, "odd-agy statusline status: unexpected arguments %v\n", rest)
				return exitUsage
			}
			st, err := installer.CheckStatusline("")
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy statusline status: %s\n", installer.SanitizeDisplay(err.Error()))
				return exitError
			}
			settingsPath := installer.SanitizeDisplay(st.SettingsPath)
			cmd := installer.SanitizeDisplay(st.Command)
			titleCmd := installer.SanitizeDisplay(st.TitleCommand)
			switch {
			case st.ManagedByOddAgy && st.Enabled:
				fmt.Fprintf(stdout, "statusline: enabled (managed, command=%s, stack_with_default=%t) (%s)\n",
					cmd, st.StackWithDefault, settingsPath)
			case st.ManagedByOddAgy && !st.Enabled:
				fmt.Fprintf(stdout, "statusline: disabled (managed, command=%s) (%s)\n",
					cmd, settingsPath)
			case st.CustomConflict:
				fmt.Fprintf(stdout, "statusline: custom (not managed by odd-agy, command=%s, enabled=%t) (%s)\n",
					cmd, st.Enabled, settingsPath)
			default:
				fmt.Fprintf(stdout, "statusline: disabled (%s)\n", settingsPath)
			}
			switch {
			case st.TitleManagedByOddAgy && st.TitleEnabled:
				fmt.Fprintf(stdout, "title: enabled (managed, command=%s) (%s)\n", titleCmd, settingsPath)
			case st.TitleManagedByOddAgy && !st.TitleEnabled:
				fmt.Fprintf(stdout, "title: disabled (managed, command=%s) (%s)\n", titleCmd, settingsPath)
			case st.TitleCustomConflict:
				fmt.Fprintf(stdout, "title: custom (not managed by odd-agy, command=%s, enabled=%t) (%s)\n",
					titleCmd, st.TitleEnabled, settingsPath)
			default:
				fmt.Fprintf(stdout, "title: disabled (%s)\n", settingsPath)
			}
			return exitOK

		case "init-prices":
			if len(rest) > 0 {
				fmt.Fprintf(stderr, "odd-agy statusline init-prices: unexpected arguments %v\n", rest)
				return exitUsage
			}
			res, err := installer.InitStatuslinePrices("")
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy statusline init-prices: %s\n", installer.SanitizeDisplay(err.Error()))
				return exitError
			}
			fmt.Fprintf(stdout, "statusline prices initialized (path=%s catalog=%d aliases=%d overrides=%d",
				installer.SanitizeDisplay(res.Path),
				res.TotalCatalogModels,
				res.Aliases,
				res.UserOverrides)
			if res.BackupPath != "" {
				fmt.Fprintf(stdout, " backup=%s", installer.SanitizeDisplay(res.BackupPath))
			}
			fmt.Fprintln(stdout, ")")
			return exitOK

		case "update-prices":
			var opts installer.PricesUpdateOptions
			for i := 0; i < len(rest); i++ {
				if val, nextIdx, matched, err := parseValueFlag(rest, i, "--url"); matched {
					if err != nil {
						fmt.Fprintf(stderr, "odd-agy statusline update-prices: %s\n", installer.SanitizeDisplay(err.Error()))
						return exitUsage
					}
					if strings.TrimSpace(val) == "" {
						fmt.Fprintf(stderr, "odd-agy statusline update-prices: --url requires a non-empty value\n")
						return exitUsage
					}
					opts.URL = val
					i = nextIdx
					continue
				}
				if val, nextIdx, matched, err := parseValueFlag(rest, i, "--file"); matched {
					if err != nil {
						fmt.Fprintf(stderr, "odd-agy statusline update-prices: %s\n", installer.SanitizeDisplay(err.Error()))
						return exitUsage
					}
					if strings.TrimSpace(val) == "" {
						fmt.Fprintf(stderr, "odd-agy statusline update-prices: --file requires a non-empty value\n")
						return exitUsage
					}
					opts.File = val
					i = nextIdx
					continue
				}
				fmt.Fprintf(stderr, "odd-agy statusline update-prices: unknown or unexpected argument %q\n", rest[i])
				return exitUsage
			}
			res, err := installer.UpdateStatuslinePrices("", opts)
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy statusline update-prices: %s\n", installer.SanitizeDisplay(err.Error()))
				return exitError
			}
			fmt.Fprintf(stdout, "statusline prices updated (path=%s source=%s updated=%d catalog=%d overrides=%d",
				installer.SanitizeDisplay(res.Path),
				installer.SanitizeDisplay(res.Source),
				res.UpdatedModels,
				res.TotalCatalogModels,
				res.UserOverrides)
			if res.BackupPath != "" {
				fmt.Fprintf(stdout, " backup=%s", installer.SanitizeDisplay(res.BackupPath))
			}
			fmt.Fprintln(stdout, ")")
			return exitOK

		case "check-price":
			if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
				fmt.Fprintf(stderr, "odd-agy statusline check-price: expected exactly 1 <model> argument\n")
				return exitUsage
			}
			modelArg := rest[0]
			safeModel := installer.SanitizeDisplay(modelArg)
			rp, ok := statusline.ResolveModelPrice(&statusline.ModelInfo{ID: modelArg, DisplayName: modelArg}, "")
			if !ok {
				fmt.Fprintf(stderr, "odd-agy statusline check-price: no pricing tariff found for %q\n", safeModel)
				return exitError
			}
			line := fmt.Sprintf("model=%s matched=%s source=%s input=$%s/1M output=$%s/1M",
				safeModel,
				installer.SanitizeDisplay(rp.ModelKey),
				installer.SanitizeDisplay(rp.Source),
				formatUSDPer1M(rp.Tariff.InputPer1M),
				formatUSDPer1M(rp.Tariff.OutputPer1M))
			if rp.Tariff.CacheReadPer1M > 0 {
				line += fmt.Sprintf(" cacheRead=$%s/1M", formatUSDPer1M(rp.Tariff.CacheReadPer1M))
			}
			fmt.Fprintln(stdout, line)
			return exitOK

		default:
			fmt.Fprintf(stderr, "odd-agy statusline: unknown or unexpected argument %q\n", sub)
			return exitUsage
		}
	}

	titleMode := false
	noColor := os.Getenv("NO_COLOR") != ""

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--title":
			titleMode = true
		case "--no-color":
			noColor = true
		default:
			fmt.Fprintf(stderr, "odd-agy statusline: unknown or unexpected argument %q\n", arg)
			return exitUsage
		}
	}

	var stdinBytes []byte
	if stdin != nil {
		skipRead := false
		if f, ok := stdin.(*os.File); ok {
			if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
				skipRead = true
			}
		}
		if !skipRead {
			stdinBytes, _ = io.ReadAll(io.LimitReader(stdin, 1<<20))
		}
	}

	opts := statusline.Options{
		FallbackCWD: cwd,
		NoColor:     noColor,
	}

	var out string
	if titleMode {
		out = statusline.RenderTitle(stdinBytes, opts)
	} else {
		out = statusline.Render(stdinBytes, opts)
	}
	if out != "" {
		fmt.Fprintln(stdout, out)
	}
	return exitOK
}

func runSidebar(args []string, stdout, stderr io.Writer, cwd string) int {
	opts := sidebar.TUIOptions{
		Workspace: cwd,
		Interval:  time.Second,
		NoColor:   os.Getenv("NO_COLOR") != "",
	}
	once := false
	jsonMode := false
	width := 42

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--once":
			once = true
			continue
		case "--json":
			jsonMode = true
			continue
		case "--no-color":
			opts.NoColor = true
			continue
		case "--no-usage":
			opts.DisableUsage = true
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--session"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy sidebar: %v\n", err)
				return exitUsage
			}
			if !sidebar.IsValidUUID(val) {
				fmt.Fprintf(stderr, "odd-agy sidebar: invalid --session UUID %q\n", installer.SanitizeDisplay(val))
				return exitUsage
			}
			opts.SessionID = val
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--interval"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy sidebar: %v\n", err)
				return exitUsage
			}
			d, err := time.ParseDuration(val)
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "odd-agy sidebar: invalid --interval duration %q (must be > 0, e.g. 1s or 500ms)\n", installer.SanitizeDisplay(val))
				return exitUsage
			}
			opts.Interval = d
			i = nextIdx
			continue
		}
		if val, nextIdx, matched, err := parseValueFlag(args, i, "--width"); matched {
			if err != nil {
				fmt.Fprintf(stderr, "odd-agy sidebar: %v\n", err)
				return exitUsage
			}
			w, err := strconv.Atoi(val)
			if err != nil || w <= 0 {
				fmt.Fprintf(stderr, "odd-agy sidebar: invalid --width %q (must be a positive integer)\n", installer.SanitizeDisplay(val))
				return exitUsage
			}
			width = w
			i = nextIdx
			continue
		}
		fmt.Fprintf(stderr, "odd-agy sidebar: unknown or unexpected argument %q\n", installer.SanitizeDisplay(arg))
		return exitUsage
	}

	if once && jsonMode {
		fmt.Fprintf(stderr, "odd-agy sidebar: --once and --json cannot be used together\n")
		return exitUsage
	}

	if !opts.DisableUsage {
		opts.UsageFetcher = fetchSidebarUsage
	}

	if jsonMode {
		snap := sidebar.Collect(cwd, sidebar.CollectOptions{
			SessionID:      opts.SessionID,
			IncludeGitDiff: true,
			IncludeUsage:   !opts.DisableUsage,
			UsageFetcher:   opts.UsageFetcher,
		})
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(snap); err != nil {
			fmt.Fprintf(stderr, "odd-agy sidebar: encode json: %v\n", err)
			return exitError
		}
		return exitOK
	}

	if once {
		out := sidebar.RenderOnce(cwd, opts, width)
		if out != "" {
			if !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			fmt.Fprint(stdout, out)
		}
		return exitOK
	}

	if err := runSidebarTUI(opts); err != nil {
		fmt.Fprintf(stderr, "odd-agy sidebar: %v\n", err)
		return exitError
	}
	return exitOK
}

func formatUSDPer1M(v float64) string {
	if math.Abs(v*100-math.Round(v*100)) < 1e-9 {
		return fmt.Sprintf("%.2f", v)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func sanitizeProviderErr(p config.ProviderConfig, err error) string {
	if p.BaseURLEnv != "" {
		if val, ok := os.LookupEnv(p.BaseURLEnv); ok && strings.TrimSpace(val) != "" {
			return fmt.Sprintf("invalid %s (%s)", p.BaseURLEnv, llm.RedactURL(val))
		}
	}
	return fmt.Sprintf("invalid endpoint (%v)", err)
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, `odd-agy %s - Project-scoped ODD & RDD harness for Antigravity CLI/IDE

Usage:
  odd-agy [--cwd <dir>] [<command> [args]]

Commands:
  ui                                        Launch interactive Bubble Tea TUI (default when no command is given)
  init [--mode=local|standalone]            Install .agents/ rules, agents, skills, hooks, and MCP config
       [--delegation=full-delegation|organic]
       [--profile=agy-oauth] [--binary=...] [--allow-mcp] [--force]
  launch [--agent=<name>] [--no-agent] [-- <extra agy args...>]
                                            Launch Antigravity CLI with project-scoped .agents/odd/agy-session-settings.json
  permissions [status|enable|disable|allow-mcp|revoke-mcp] [--binary=<path>]
                                            Manage optional global ~/.gemini/ MCP rules & server registration
  sync [--binary=...] [--force]             Refresh managed .agents/ files against manifest
  doctor                                    Run workspace, CLI, provider, and collision diagnostics
  uninstall                                 Remove managed .agents/ files and hook/MCP entries
  mode [status|full-delegation|organic]     View or set delegation mode
  rdd [status|enable|disable]               View or toggle frozen-snapshot RDD
  profile [list|show|use <name>|providers|test <provider>]
                                            Manage model routing profiles and probe providers
  hook <SessionStart|PreToolUse|PostToolUse|PreInvocation|Stop>
                                            Dispatch an Antigravity lifecycle hook via stdin/stdout JSON
  mcp                                       Run the unified stdio MCP server (todo, RDD, external runner)
  statusline [enable|disable|status]        Manage opt-in live statusline in ~/.gemini/antigravity-cli/settings.json
                                            (enable: [--force] [--with-title] [--replace-default]; disable: [--force] [--with-title])
  statusline init-prices                    Initialize editable ~/.gemini/antigravity-cli/odd-agy-prices.json
  statusline update-prices [--url <url> | --file <path>]
                                            Sync model pricing catalog into odd-agy-prices.json (preserves user overrides)
  statusline check-price <model>            Inspect exact pricing tariff resolution for a model name or ID
  statusline [--title] [--no-color]         Render compact statusline (or plain-text window title) from agy stdin JSON
  sidebar [--session=<uuid>] [--interval=<dur>] [--once] [--json] [--width=<n>] [--no-color] [--no-usage]
                                            Launch live Bubbletea workspace sidebar TUI (or render single frame / JSON)
  upstream check [--lock=...] [--source-dir=...] [--ref=...]
                                            Check tracked Gentle Shell/AI upstream drift
  upstream sync [--ref=...] [--lock=...] [--source-dir=...]
                                            Sync upstream lock digests and validate embedded contracts
  version, --version                        Print version information
  help, --help                              Show this help message
`, version.Version)
}
