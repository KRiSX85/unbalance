package domain

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRuntimePathsDefaults(t *testing.T) {
	paths, err := ResolveRuntimePaths("", "/var/log", ResolveRuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if paths.DataDir != "/boot/config/plugins/unbalanced" {
		t.Fatalf("DataDir = %q", paths.DataDir)
	}
	if paths.LogsDir != "/var/log" {
		t.Fatalf("LogsDir = %q", paths.LogsDir)
	}
	if paths.EnvFile != "/boot/config/plugins/unbalanced/unbalanced.env" {
		t.Fatalf("EnvFile = %q", paths.EnvFile)
	}
	if paths.HistoryFile != "/boot/config/plugins/unbalanced/unbalanced.hist" {
		t.Fatalf("HistoryFile = %q", paths.HistoryFile)
	}
	if paths.SessionsFile != "/boot/config/plugins/unbalanced/unbalanced.sessions" {
		t.Fatalf("SessionsFile = %q", paths.SessionsFile)
	}
	if paths.LogFile != "/var/log/unbalanced.log" {
		t.Fatalf("LogFile = %q", paths.LogFile)
	}
}

func TestResolveRuntimePathsDataDirEnvStyle(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	paths, err := ResolveRuntimePaths(data, "", ResolveRuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	wantData, err := resolvePathExisting(data)
	if err != nil {
		t.Fatal(err)
	}
	if paths.DataDir != wantData {
		t.Fatalf("DataDir = %q, want %q", paths.DataDir, wantData)
	}
	if paths.EnvFile != filepath.Join(wantData, "unbalanced.env") {
		t.Fatalf("EnvFile = %q", paths.EnvFile)
	}
	if paths.HistoryFile != filepath.Join(wantData, "unbalanced.hist") {
		t.Fatalf("HistoryFile = %q", paths.HistoryFile)
	}
	if paths.SessionsFile != filepath.Join(wantData, "unbalanced.sessions") {
		t.Fatalf("SessionsFile = %q", paths.SessionsFile)
	}
	if paths.LogFile != "/var/log/unbalanced.log" {
		t.Fatalf("LogFile = %q", paths.LogFile)
	}
}

func TestResolveRuntimePathsCLIOverridesEnvValue(t *testing.T) {
	root := t.TempDir()
	envStyle := filepath.Join(root, "from-env")
	cliStyle := filepath.Join(root, "data")
	logsStyle := filepath.Join(root, "logs")
	paths, err := ResolveRuntimePaths(cliStyle, logsStyle, ResolveRuntimeOptions{CustomLogsDir: true})
	if err != nil {
		t.Fatal(err)
	}
	wantEnv, _ := resolvePathExisting(envStyle)
	if paths.DataDir == wantEnv {
		t.Fatalf("CLI value should win, got env path")
	}
	wantData, err := resolvePathExisting(cliStyle)
	if err != nil {
		t.Fatal(err)
	}
	wantLogs, err := resolvePathExisting(logsStyle)
	if err != nil {
		t.Fatal(err)
	}
	if paths.DataDir != wantData {
		t.Fatalf("DataDir = %q", paths.DataDir)
	}
	if paths.LogsDir != wantLogs {
		t.Fatalf("LogsDir = %q", paths.LogsDir)
	}
	if paths.LogFile != filepath.Join(wantLogs, "unbalanced.log") {
		t.Fatalf("LogFile = %q", paths.LogFile)
	}
}

func TestResolveRuntimePathsRejectsExplicitEmptyData(t *testing.T) {
	if _, err := ResolveRuntimePaths("", "", ResolveRuntimeOptions{EmptyDataDirExplicit: true}); !errors.Is(err, ErrEmptyDataDir) {
		t.Fatalf("expected ErrEmptyDataDir, got %v", err)
	}
}

func TestResolveRuntimePathsRejectsExplicitEmptyLogs(t *testing.T) {
	if _, err := ResolveRuntimePaths("/tmp/data", "", ResolveRuntimeOptions{
		EmptyLogsDirExplicit: true,
		CustomLogsDir:        true,
	}); !errors.Is(err, ErrEmptyLogsDir) {
		t.Fatalf("expected ErrEmptyLogsDir, got %v", err)
	}
}

func TestSeparateRuntimeConfigurationsDoNotShareMutableFiles(t *testing.T) {
	root := t.TempDir()
	official, err := ResolveRuntimePaths("", "/var/log", ResolveRuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	isolated, err := ResolveRuntimePaths(
		filepath.Join(root, "data"),
		filepath.Join(root, "logs"),
		ResolveRuntimeOptions{CustomLogsDir: true},
	)
	if err != nil {
		t.Fatal(err)
	}

	if official.EnvFile == isolated.EnvFile {
		t.Fatalf("env files collide: %q", official.EnvFile)
	}
	if official.HistoryFile == isolated.HistoryFile {
		t.Fatalf("history files collide: %q", official.HistoryFile)
	}
	if official.SessionsFile == isolated.SessionsFile {
		t.Fatalf("sessions files collide: %q", official.SessionsFile)
	}
	if official.LogFile == isolated.LogFile {
		t.Fatalf("log files collide: %q", official.LogFile)
	}
}

func TestEmptyDataDirExplicit(t *testing.T) {
	if !EmptyDataDirExplicit([]string{"unbalanced", "--data-dir", ""}, nil) {
		t.Fatal("expected empty --data-dir to be explicit")
	}
	if !EmptyDataDirExplicit([]string{"unbalanced", "--data-dir="}, nil) {
		t.Fatal("expected --data-dir= to be explicit")
	}
	if !EmptyDataDirExplicit(nil, []string{"UNBALANCED_DATA_DIR="}) {
		t.Fatal("expected empty env to be explicit")
	}
	if !EmptyDataDirExplicit([]string{"unbalanced", "--data-dir", "   "}, nil) {
		t.Fatal("expected whitespace --data-dir to be explicit")
	}
	if EmptyDataDirExplicit([]string{"unbalanced", "--port", "7091"}, []string{"HOME=/tmp"}) {
		t.Fatal("did not expect explicit empty")
	}
}

func TestEmptyLogsDirExplicit(t *testing.T) {
	if !EmptyLogsDirExplicit([]string{"unbalanced", "--logs-dir", ""}, nil) {
		t.Fatal("expected empty --logs-dir to be explicit")
	}
	if !EmptyLogsDirExplicit([]string{"unbalanced", "--logs-dir="}, nil) {
		t.Fatal("expected --logs-dir= to be explicit")
	}
	if !EmptyLogsDirExplicit([]string{"unbalanced", "--logs-dir", "  "}, nil) {
		t.Fatal("expected whitespace --logs-dir to be explicit")
	}
	if !EmptyLogsDirExplicit(nil, []string{"UNBALANCED_LOGS_DIR="}) {
		t.Fatal("expected empty UNBALANCED_LOGS_DIR to be explicit")
	}
	if EmptyLogsDirExplicit([]string{"unbalanced", "--port", "7091"}, []string{"HOME=/tmp"}) {
		t.Fatal("omitted logs-dir must not be treated as explicit empty")
	}
	if LogsDirProvided([]string{"unbalanced", "--port", "7091"}, nil) {
		t.Fatal("omitted logs-dir must not count as provided")
	}
	if !LogsDirProvided([]string{"unbalanced", "--logs-dir", "/tmp/logs"}, nil) {
		t.Fatal("expected --logs-dir to count as provided")
	}
	if !LogsDirProvided(nil, []string{"UNBALANCED_LOGS_DIR=/tmp/logs"}) {
		t.Fatal("expected UNBALANCED_LOGS_DIR to count as provided")
	}
}

func TestEnsureRuntimeDirs(t *testing.T) {
	root := t.TempDir()
	paths, err := ResolveRuntimePaths(filepath.Join(root, "data"), filepath.Join(root, "logs"), ResolveRuntimeOptions{CustomLogsDir: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureRuntimeDirs(paths); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.DataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.LogsDir); err != nil {
		t.Fatal(err)
	}
}

func TestRejectSymlinkedDataDirIntoOfficial(t *testing.T) {
	official := t.TempDir()
	prev := isolationOfficialDataDir
	isolationOfficialDataDir = official
	t.Cleanup(func() { isolationOfficialDataDir = prev })

	custom := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(official, custom); err != nil {
		t.Fatal(err)
	}

	_, err := ResolveRuntimePaths(custom, filepath.Join(t.TempDir(), "logs"), ResolveRuntimeOptions{CustomLogsDir: true})
	if err == nil {
		t.Fatal("expected rejection of data-dir symlink into official plugin directory")
	}
	if !strings.Contains(err.Error(), "official plugin data directory") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRejectSymlinkedLogsDirIntoOfficial(t *testing.T) {
	officialLogs := t.TempDir()
	prev := isolationOfficialLogsDir
	isolationOfficialLogsDir = officialLogs
	t.Cleanup(func() { isolationOfficialLogsDir = prev })

	custom := filepath.Join(t.TempDir(), "logs-link")
	if err := os.Symlink(officialLogs, custom); err != nil {
		t.Fatal(err)
	}

	_, err := ResolveRuntimePaths(filepath.Join(t.TempDir(), "data"), custom, ResolveRuntimeOptions{CustomLogsDir: true})
	if err == nil {
		t.Fatal("expected rejection of logs-dir symlink into official log directory")
	}
	if !strings.Contains(err.Error(), "official log file") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRejectDataDirBeneathOfficial(t *testing.T) {
	official := t.TempDir()
	prev := isolationOfficialDataDir
	isolationOfficialDataDir = official
	t.Cleanup(func() { isolationOfficialDataDir = prev })

	nested := filepath.Join(official, "nested")
	_, err := ResolveRuntimePaths(nested, filepath.Join(t.TempDir(), "logs"), ResolveRuntimeOptions{CustomLogsDir: true})
	if err == nil {
		t.Fatal("expected rejection of data-dir beneath official plugin directory")
	}
}

func TestOfficialDefaultsStillWorkWhenNoCustomOptions(t *testing.T) {
	paths, err := ResolveRuntimePaths("", "", ResolveRuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if paths.DataDir != isolationOfficialDataDir {
		t.Fatalf("DataDir = %q", paths.DataDir)
	}
	if paths.LogsDir != isolationOfficialLogsDir {
		t.Fatalf("LogsDir = %q", paths.LogsDir)
	}
	if paths.LogFile != filepath.Join(isolationOfficialLogsDir, "unbalanced.log") {
		t.Fatalf("LogFile = %q", paths.LogFile)
	}
}

func TestCustomPathsDoNotSilentlyFallBack(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	logs := filepath.Join(root, "logs")
	paths, err := ResolveRuntimePaths(data, logs, ResolveRuntimeOptions{CustomLogsDir: true})
	if err != nil {
		t.Fatal(err)
	}
	if paths.DataDir == isolationOfficialDataDir || strings.HasPrefix(paths.DataDir, isolationOfficialDataDir+string(os.PathSeparator)) {
		t.Fatalf("custom data fell back to official: %s", paths.DataDir)
	}
	if paths.LogsDir == isolationOfficialLogsDir {
		t.Fatalf("custom logs fell back to official: %s", paths.LogsDir)
	}
	if paths.LogFile == filepath.Join(isolationOfficialLogsDir, "unbalanced.log") {
		t.Fatalf("custom log file fell back to official: %s", paths.LogFile)
	}
	if filepath.Dir(paths.EnvFile) != paths.DataDir {
		t.Fatalf("env not under custom data dir")
	}
	if filepath.Dir(paths.SessionsFile) != paths.DataDir {
		t.Fatalf("sessions not under custom data dir")
	}
	if filepath.Dir(paths.HistoryFile) != paths.DataDir {
		t.Fatalf("history not under custom data dir")
	}
	if filepath.Dir(paths.LogFile) != paths.LogsDir {
		t.Fatalf("log not under custom logs dir")
	}
}

// useOfficialPaths replaces the official locations with a temp layout.
func useOfficialPaths(t *testing.T) (dataDir, setupCode string) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	dataDir, setupCode = filepath.Join(root, "boot"), filepath.Join(root, "run", "setup-code")
	for _, dir := range []string{dataDir, filepath.Dir(setupCode)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prevData, prevCode := isolationOfficialDataDir, isolationOfficialSetupCodeFile
	isolationOfficialDataDir, isolationOfficialSetupCodeFile = dataDir, setupCode
	t.Cleanup(func() { isolationOfficialDataDir, isolationOfficialSetupCodeFile = prevData, prevCode })
	return dataDir, setupCode
}

func TestSetupCodeFileFollowsDataDir(t *testing.T) {
	official, err := ResolveRuntimePaths("", "", ResolveRuntimeOptions{})
	if err != nil || official.SetupCodeFile != "/var/run/unbalanced/setup-code" {
		t.Fatalf("official instance uses the path the settings page reads: %q %v", official.SetupCodeFile, err)
	}

	custom, err := ResolveRuntimePaths(filepath.Join(t.TempDir(), "data"), "", ResolveRuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if custom.SetupCodeFile != filepath.Join(custom.DataDir, "setup", "setup-code") {
		t.Fatalf("a custom data directory keeps its own code: %q", custom.SetupCodeFile)
	}
}

func TestExplicitSetupCodeFileCannotReachOfficialInstance(t *testing.T) {
	officialData, officialCode := useOfficialPaths(t)
	link := filepath.Join(t.TempDir(), "code-link")
	if err := os.Symlink(officialCode, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(officialCode, []byte("KEEP-THIS"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"official code file":      officialCode,
		"symlink to it":           link,
		"official settings":       filepath.Join(officialData, "unbalanced.env"),
		"inside official data":    filepath.Join(officialData, "new", "setup-code"),
		"path with parent dir ..": filepath.Join(officialData, "x") + "/../unbalanced.env",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveRuntimePaths(filepath.Join(t.TempDir(), "data"), "", ResolveRuntimeOptions{SetupCodeFile: path})
			if err == nil || !strings.Contains(err.Error(), "official instance") {
				t.Fatalf("must be refused: %v", err)
			}
		})
	}

	separate := filepath.Join(t.TempDir(), "my-code")
	paths, err := ResolveRuntimePaths(filepath.Join(t.TempDir(), "data"), "", ResolveRuntimeOptions{SetupCodeFile: separate})
	if err != nil || filepath.Base(paths.SetupCodeFile) != "my-code" {
		t.Fatalf("a separate explicit path is allowed: %q %v", paths.SetupCodeFile, err)
	}
}

func TestSetupCodeFileCannotReplaceOwnState(t *testing.T) {
	data := t.TempDir()
	for _, name := range []string{"unbalanced.env", "unbalanced.hist", "unbalanced.sessions", "autogather_schedule.json"} {
		_, err := ResolveRuntimePaths(data, "", ResolveRuntimeOptions{SetupCodeFile: filepath.Join(data, name)})
		if err == nil || !strings.Contains(err.Error(), "collision") {
			t.Fatalf("%s must not double as the setup code file: %v", name, err)
		}
	}
}

func TestStartUpWriteTestDoesNotFollowPlantedLink(t *testing.T) {
	officialData, _ := useOfficialPaths(t)
	env := filepath.Join(officialData, "unbalanced.env")
	if err := os.WriteFile(env, []byte("PRODUCTION"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(env, filepath.Join(dir, ".unbalanced-write-test")); err != nil {
		t.Fatal(err)
	}
	if err := ensureWritableDir(dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(env); string(got) != "PRODUCTION" {
		t.Fatalf("official settings changed: %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("write test left files behind: %v", entries)
	}
}

func TestRefuseLinkedFiles(t *testing.T) {
	officialData, _ := useOfficialPaths(t)
	env := filepath.Join(officialData, "unbalanced.env")
	if err := os.WriteFile(env, []byte("PRODUCTION"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := t.TempDir()
	resolve := func(t *testing.T) RuntimePaths {
		paths, err := ResolveRuntimePaths(t.TempDir(), logs, ResolveRuntimeOptions{CustomLogsDir: true})
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	for _, name := range []string{"unbalanced.env", "unbalanced.hist", "unbalanced.sessions", "autogather_schedule.json",
		"autogather_schedule.json.tmp", "autogather_controlled.active", "autogather_controlled.active.tmp"} {
		for kind, plant := range map[string]func(string, string) error{"symlink": os.Symlink, "hard link": os.Link} {
			paths := resolve(t)
			if err := RefuseLinkedFiles(paths); err != nil {
				t.Fatalf("a new data directory must start: %v", err)
			}
			if err := plant(env, filepath.Join(paths.DataDir, name)); err != nil {
				t.Fatal(err)
			}
			if err := RefuseLinkedFiles(paths); err == nil {
				t.Fatalf("%s at %s must stop the start", kind, name)
			}
		}
	}
	paths := resolve(t)
	if err := os.Symlink(env, paths.LogFile); err != nil {
		t.Fatal(err)
	}
	if err := RefuseLinkedFiles(paths); err == nil {
		t.Fatal("a linked log file must stop the start")
	}

	official, err := ResolveRuntimePaths("", "", ResolveRuntimeOptions{})
	if err != nil || len(official.ProtectedDirs) != 0 || RefuseLinkedFiles(official) != nil {
		t.Fatalf("the official instance is not restricted: %+v %v", official, err)
	}
}
