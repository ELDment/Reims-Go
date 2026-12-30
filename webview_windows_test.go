//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestResolveWebviewUserDataPath(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	configDir := filepath.Join(root, "roaming")
	locFile := filepath.Join(root, "isolated", "location.json")

	cases := []struct {
		name string
		in   webviewPaths
		want string
	}{
		{
			name: "normal prefers LocalAppData cache dir",
			in:   webviewPaths{cacheDir: cacheDir, configDir: configDir},
			want: filepath.Join(cacheDir, "reims-go", "webview2"),
		},
		{
			name: "normal falls back to AppData config dir when cache dir empty",
			in:   webviewPaths{cacheDir: "", configDir: configDir},
			want: filepath.Join(configDir, "reims-go", "webview2"),
		},
		{
			name: "normal ignores relative cache dir and falls back to config dir",
			in:   webviewPaths{cacheDir: "relative-cache", configDir: configDir},
			want: filepath.Join(configDir, "reims-go", "webview2"),
		},
		{
			name: "normal returns empty when both bases unavailable",
			in:   webviewPaths{},
			want: "",
		},
		{
			name: "firstRun isolates next to location file",
			in:   webviewPaths{cacheDir: cacheDir, configDir: configDir, locationFile: locFile, firstRun: true},
			want: filepath.Join(filepath.Dir(locFile), "webview2"),
		},
		{
			name: "firstRun without location file returns empty",
			in:   webviewPaths{cacheDir: cacheDir, configDir: configDir, firstRun: true},
			want: "",
		},
		{
			name: "dev build isolates into webview2-dev under cache dir",
			in:   webviewPaths{cacheDir: cacheDir, configDir: configDir, devBuild: true},
			want: filepath.Join(cacheDir, "reims-go", "webview2-dev"),
		},
		{
			name: "dev build falls back to webview2-dev under config dir",
			in:   webviewPaths{configDir: configDir, devBuild: true},
			want: filepath.Join(configDir, "reims-go", "webview2-dev"),
		},
		{
			name: "firstRun keeps webview2 next to location file even in dev build",
			in:   webviewPaths{cacheDir: cacheDir, configDir: configDir, locationFile: locFile, firstRun: true, devBuild: true},
			want: filepath.Join(filepath.Dir(locFile), "webview2"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveWebviewUserDataPath(tc.in)
			if got != tc.want {
				t.Fatalf("resolveWebviewUserDataPath(%+v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func makeFakeWebviewProfile(t *testing.T, parentDir, marker string, modTime time.Time) {
	t.Helper()
	eb := filepath.Join(parentDir, webviewProfileDirName)
	leveldb := filepath.Join(eb, "Default", "Local Storage", "leveldb")
	if err := os.MkdirAll(leveldb, 0o755); err != nil {
		t.Fatal(err)
	}
	localState := filepath.Join(eb, "Local State")
	prefs := filepath.Join(eb, "Default", "Preferences")
	markerFile := filepath.Join(leveldb, "marker.txt")
	for path, content := range map[string]string{
		localState: `{"profile":"` + marker + `"}`,
		prefs:      `{"marker":"` + marker + `"}`,
		markerFile: marker,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chtimes(leveldb, modTime, modTime)
	_ = os.Chtimes(eb, modTime, modTime)
}

func TestPrepareWebviewUserDataFreshInstall(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	cfgDir := filepath.Join(roamingDir, "reims-go")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	locPath := filepath.Join(cfgDir, "location.json")
	if err := os.WriteFile(locPath, []byte(`{"data_root":"D:\\Data\\reims-go"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	want := filepath.Join(cacheDir, "reims-go", "webview2")
	if got != want || !allowCleanup {
		t.Fatalf("prepareWebviewUserDataWithPaths = (%q, %v), want (%q, true)", got, allowCleanup, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("expected target dir %q to exist: %v", want, err)
	}
	if _, err := os.Stat(filepath.Join(want, webviewProfileDirName)); !os.IsNotExist(err) {
		t.Fatalf("fresh install should not fabricate EBWebView; stat err = %v", err)
	}
	if _, err := os.Stat(locPath); err != nil {
		t.Fatalf("reims-go location.json must remain intact: %v", err)
	}
}

func TestPrepareWebviewUserDataMigratesNewestLegacyProfile(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	now := time.Now().Truncate(time.Second)

	oldDir := filepath.Join(roamingDir, "reims-go-v0.2.16-windows-amd64.exe")
	newDir := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
	makeFakeWebviewProfile(t, oldDir, "old-v0.2.16", now.Add(-2*time.Hour))
	makeFakeWebviewProfile(t, newDir, "new-v0.3.1", now.Add(-1*time.Hour))

	// Simulate an abandoned cross-volume staging directory that must be swept first.
	target := filepath.Join(cacheDir, "reims-go", "webview2")
	stale := filepath.Join(target, webviewMigratePrefix+"stale")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	if got != target || !allowCleanup {
		t.Fatalf("got (%q, %v), want (%q, true)", got, allowCleanup, target)
	}
	raw, err := os.ReadFile(filepath.Join(target, webviewProfileDirName, "Default", "Local Storage", "leveldb", "marker.txt"))
	if err != nil {
		t.Fatalf("expected migrated marker file: %v", err)
	}
	if string(raw) != "new-v0.3.1" {
		t.Fatalf("migrated profile marker = %q, want %q", string(raw), "new-v0.3.1")
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("migrated empty legacy wrapper dir should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale migration temp dir should be cleaned, stat err = %v", err)
	}
}

func TestPrepareWebviewUserDataPreservesExistingTargetProfile(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	now := time.Now().Truncate(time.Second)

	target := filepath.Join(cacheDir, "reims-go", "webview2")
	makeFakeWebviewProfile(t, target, "existing-target", now.Add(-2*time.Hour))

	legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
	makeFakeWebviewProfile(t, legacy, "newer-legacy", now.Add(-1*time.Hour))

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	if got != target || !allowCleanup {
		t.Fatalf("got (%q, %v), want (%q, true)", got, allowCleanup, target)
	}

	raw, err := os.ReadFile(filepath.Join(target, webviewProfileDirName, "Default", "Local Storage", "leveldb", "marker.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "existing-target" {
		t.Fatalf("existing target profile was overwritten: got %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
		t.Fatalf("prepare must not touch legacy dir when target already exists: %v", err)
	}
}

func TestPrepareWebviewUserDataMigrationPreservesExtraUserFiles(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	now := time.Now().Truncate(time.Second)

	legacy := filepath.Join(roamingDir, "reims-go.exe")
	makeFakeWebviewProfile(t, legacy, "from-fixed-exe", now)
	keepFile := filepath.Join(legacy, "user-note.txt")
	if err := os.WriteFile(keepFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	target, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go.exe",
	})
	if !allowCleanup {
		t.Fatalf("expected allowCleanup = true after successful migration")
	}
	raw, err := os.ReadFile(filepath.Join(target, webviewProfileDirName, "Default", "Local Storage", "leveldb", "marker.txt"))
	if err != nil || string(raw) != "from-fixed-exe" {
		t.Fatalf("expected EBWebView to migrate, got %q (err=%v)", string(raw), err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("extra user file inside legacy dir must not be deleted: %v", err)
	}
}

func TestPrepareWebviewUserDataFirstRunIsolation(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	locFile := filepath.Join(root, "scratch", "location.json")
	now := time.Now().Truncate(time.Second)

	legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
	makeFakeWebviewProfile(t, legacy, "real-user-profile", now)

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:     cacheDir,
		configDir:    roamingDir,
		locationFile: locFile,
		exeName:      "reims-go-v0.3.2-windows-amd64.exe",
		firstRun:     true,
	})
	want := filepath.Join(filepath.Dir(locFile), "webview2")
	if got != want || allowCleanup {
		t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, want)
	}
	if _, err := os.Stat(filepath.Join(got, webviewProfileDirName)); !os.IsNotExist(err) {
		t.Fatalf("firstRun must not migrate real user profile into scratch dir; err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
		t.Fatalf("firstRun must not touch real roaming profile: %v", err)
	}
}

func TestCleanupLegacyWebviewDataDirs(t *testing.T) {
	root := t.TempDir()
	roamingDir := filepath.Join(root, "roaming")
	activeDir := filepath.Join(root, "local", "reims-go", "webview2")
	now := time.Now().Truncate(time.Second)

	shouldRemove := []string{
		"reims-go.exe",
		"reims-go-v0.2.6-windows-amd64.exe",
		"reims-go-v0.3.1-dev-08fa112-windows-amd64.exe",
		"Reims-Go-migration-preview.exe",
		"reims-go-v0.3.1-windows-amd64 (1).exe",
		"custom-renamed.exe",
	}
	for _, name := range shouldRemove {
		makeFakeWebviewProfile(t, filepath.Join(roamingDir, name), name, now)
	}

	// Must keep: real app config dir without .exe
	configDir := filepath.Join(roamingDir, "reims-go")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "location.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Must keep: unrelated executable folder
	otherApp := filepath.Join(roamingDir, "other-app.exe")
	makeFakeWebviewProfile(t, otherApp, "other", now)

	// Must keep: reims-go folder that also contains an extra non-WebView2 file
	withExtra := filepath.Join(roamingDir, "reims-go-with-note.exe")
	makeFakeWebviewProfile(t, withExtra, "extra", now)
	if err := os.WriteFile(filepath.Join(withExtra, "note.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Must keep: empty reims-go-*.exe folder without EBWebView
	emptyDir := filepath.Join(roamingDir, "reims-go-empty.exe")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Must keep: NTFS directory junction pointing to an external target
	junctionTarget := filepath.Join(root, "junction-target")
	makeFakeWebviewProfile(t, junctionTarget, "outside", now)
	junctionLink := filepath.Join(roamingDir, "reims-go-junction.exe")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junctionLink, junctionTarget)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
	}

	cleanupLegacyWebviewDataDirs(roamingDir, activeDir, "custom-renamed.exe")

	for _, name := range shouldRemove {
		p := filepath.Join(roamingDir, name)
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("expected legacy WebView2 dir %q to be removed, lstat err=%v", name, err)
		}
	}
	for _, keep := range []string{
		filepath.Join(configDir, "location.json"),
		filepath.Join(otherApp, webviewProfileDirName),
		filepath.Join(withExtra, "note.txt"),
		emptyDir,
		junctionLink,
		filepath.Join(junctionTarget, webviewProfileDirName),
	} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("expected %q to be preserved: %v", keep, err)
		}
	}
}

func TestCopyWebviewProfileAtomically(t *testing.T) {
	root := t.TempDir()
	srcWrap := filepath.Join(root, "src")
	dstWrap := filepath.Join(root, "dst")
	if err := os.MkdirAll(dstWrap, 0o755); err != nil {
		t.Fatal(err)
	}
	makeFakeWebviewProfile(t, srcWrap, "cross-volume", time.Now())

	srcProfile := filepath.Join(srcWrap, webviewProfileDirName)
	for _, skipRel := range []string{
		filepath.Join("Crashpad", "reports", "dump.dmp"),
		filepath.Join("GrShaderCache", "blob.bin"),
		filepath.Join("Default", "Cache", "Cache_Data", "f_000001"),
		filepath.Join("Default", "Code Cache", "js", "entry.bin"),
		filepath.Join("Default", "GPUCache", "data_0"),
	} {
		p := filepath.Join(srcProfile, skipRel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("cache"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dstProfile := filepath.Join(dstWrap, webviewProfileDirName)
	if err := copyWebviewProfileAtomically(srcProfile, dstProfile, dstWrap, time.Time{}); err != nil {
		t.Fatalf("copyWebviewProfileAtomically failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dstProfile, "Default", "Local Storage", "leveldb", "marker.txt"))
	if err != nil || string(raw) != "cross-volume" {
		t.Fatalf("copied marker = %q, err = %v", string(raw), err)
	}
	for _, skippedDir := range []string{
		filepath.Join(dstProfile, "Crashpad"),
		filepath.Join(dstProfile, "GrShaderCache"),
		filepath.Join(dstProfile, "Default", "Cache"),
		filepath.Join(dstProfile, "Default", "Code Cache"),
		filepath.Join(dstProfile, "Default", "GPUCache"),
	} {
		if _, err := os.Lstat(skippedDir); !os.IsNotExist(err) {
			t.Errorf("rebuildable cache dir %q should be skipped during cross-volume copy; lstat err=%v", skippedDir, err)
		}
	}
	entries, err := os.ReadDir(dstWrap)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != webviewProfileDirName {
		t.Fatalf("unexpected entries in target dir after copy: %v", entries)
	}
}

func TestPrepareWebviewUserDataMigrationFailureFallsBackAndSkipsCleanup(t *testing.T) {
	origDelays, origRename := webviewRetryDelays, webviewRenameFn
	t.Cleanup(func() {
		webviewRetryDelays = origDelays
		webviewRenameFn = origRename
	})
	webviewRetryDelays = []time.Duration{0, 0}

	attempts := 0
	webviewRenameFn = func(oldpath, newpath string) error {
		attempts++
		return windows.ERROR_SHARING_VIOLATION
	}

	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
	makeFakeWebviewProfile(t, legacy, "locked-profile", time.Now())

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	if got != legacy || allowCleanup {
		t.Fatalf("got (%q, %v), want fallback (%q, false)", got, allowCleanup, legacy)
	}
	if attempts != len(webviewRetryDelays)+1 {
		t.Fatalf("rename attempts = %d, want %d", attempts, len(webviewRetryDelays)+1)
	}
	targetProfile := filepath.Join(cacheDir, "reims-go", "webview2", webviewProfileDirName)
	if _, err := os.Lstat(targetProfile); !os.IsNotExist(err) {
		t.Fatalf("failed migration must not create target EBWebView; lstat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
		t.Fatalf("legacy profile must remain intact after failed migration: %v", err)
	}
}

func TestPrepareWebviewUserDataCrossVolumeFallbackAndRetry(t *testing.T) {
	t.Run("retries transient lock on staging rename and succeeds", func(t *testing.T) {
		origDelays, origRename := webviewRetryDelays, webviewRenameFn
		t.Cleanup(func() {
			webviewRetryDelays = origDelays
			webviewRenameFn = origRename
		})
		webviewRetryDelays = []time.Duration{0, 0}

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "cross-vol-ok", time.Now())
		srcProfile := filepath.Join(legacy, webviewProfileDirName)

		stagingAttempts := 0
		webviewRenameFn = func(oldpath, newpath string) error {
			if strings.EqualFold(oldpath, srcProfile) {
				return windows.ERROR_NOT_SAME_DEVICE
			}
			stagingAttempts++
			if stagingAttempts == 1 {
				return windows.ERROR_SHARING_VIOLATION
			}
			return os.Rename(oldpath, newpath)
		}

		target := filepath.Join(cacheDir, "reims-go", "webview2")
		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:  cacheDir,
			configDir: roamingDir,
			exeName:   "reims-go-v0.3.2-windows-amd64.exe",
		})
		if got != target || !allowCleanup {
			t.Fatalf("got (%q, %v), want (%q, true)", got, allowCleanup, target)
		}
		if stagingAttempts != 2 {
			t.Fatalf("staging commit attempts = %d, want 2", stagingAttempts)
		}
		raw, err := os.ReadFile(filepath.Join(target, webviewProfileDirName, "Default", "Local Storage", "leveldb", "marker.txt"))
		if err != nil || string(raw) != "cross-vol-ok" {
			t.Fatalf("migrated marker = %q, err = %v", string(raw), err)
		}
	})

	t.Run("cross-volume copy failure falls back to legacy dir and skips cleanup", func(t *testing.T) {
		origDelays, origRename := webviewRetryDelays, webviewRenameFn
		t.Cleanup(func() {
			webviewRetryDelays = origDelays
			webviewRenameFn = origRename
		})
		webviewRetryDelays = []time.Duration{0}

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "cross-vol-fail", time.Now())
		srcProfile := filepath.Join(legacy, webviewProfileDirName)

		webviewRenameFn = func(oldpath, newpath string) error {
			if strings.EqualFold(oldpath, srcProfile) {
				return windows.ERROR_NOT_SAME_DEVICE
			}
			return windows.ERROR_ACCESS_DENIED
		}

		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:  cacheDir,
			configDir: roamingDir,
			exeName:   "reims-go-v0.3.2-windows-amd64.exe",
		})
		if got != legacy || allowCleanup {
			t.Fatalf("got (%q, %v), want fallback (%q, false)", got, allowCleanup, legacy)
		}
		target := filepath.Join(cacheDir, "reims-go", "webview2")
		entries, err := os.ReadDir(target)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("failed cross-volume copy left entries in target dir: %v", entries)
		}
		if _, err := os.Lstat(srcProfile); err != nil {
			t.Fatalf("legacy profile must remain intact after failed copy: %v", err)
		}
	})
	t.Run("cross-volume budget timeout aborts copy and falls back to legacy dir", func(t *testing.T) {
		origRename, origNow := webviewRenameFn, webviewNowFn
		t.Cleanup(func() {
			webviewRenameFn = origRename
			webviewNowFn = origNow
		})

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "cross-vol-timeout", time.Now())
		srcProfile := filepath.Join(legacy, webviewProfileDirName)

		baseNow := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		now := baseNow
		webviewNowFn = func() time.Time { return now }
		webviewRenameFn = func(oldpath, newpath string) error {
			if strings.EqualFold(oldpath, srcProfile) {
				// Simulate the takeover migration budget expiring right as cross-volume copy starts.
				now = baseNow.Add(5 * time.Second)
				return windows.ERROR_NOT_SAME_DEVICE
			}
			return os.Rename(oldpath, newpath)
		}

		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:      cacheDir,
			configDir:     roamingDir,
			exeName:       "reims-go-v0.3.2-windows-amd64.exe",
			migrateBudget: 4 * time.Second,
		})
		if got != legacy || allowCleanup {
			t.Fatalf("got (%q, %v), want fallback (%q, false)", got, allowCleanup, legacy)
		}
		target := filepath.Join(cacheDir, "reims-go", "webview2")
		entries, err := os.ReadDir(target)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("timed-out cross-volume copy left entries in target dir: %v", entries)
		}
		if _, err := os.Lstat(srcProfile); err != nil {
			t.Fatalf("legacy profile must remain intact after timeout: %v", err)
		}
	})

	t.Run("sharing retry stops early when migration budget cannot fit next delay", func(t *testing.T) {
		origDelays, origRename, origNow := webviewRetryDelays, webviewRenameFn, webviewNowFn
		t.Cleanup(func() {
			webviewRetryDelays = origDelays
			webviewRenameFn = origRename
			webviewNowFn = origNow
		})
		webviewRetryDelays = []time.Duration{500 * time.Millisecond, 500 * time.Millisecond}

		baseNow := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		webviewNowFn = func() time.Time { return baseNow }

		attempts := 0
		webviewRenameFn = func(oldpath, newpath string) error {
			attempts++
			return windows.ERROR_SHARING_VIOLATION
		}

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "budget-locked", time.Now())

		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:      cacheDir,
			configDir:     roamingDir,
			exeName:       "reims-go-v0.3.2-windows-amd64.exe",
			migrateBudget: 100 * time.Millisecond,
		})
		if got != legacy || allowCleanup {
			t.Fatalf("got (%q, %v), want fallback (%q, false)", got, allowCleanup, legacy)
		}
		if attempts != 1 {
			t.Fatalf("rename attempts = %d, want 1 when budget < retry delay", attempts)
		}
	})
}

func TestPrepareWebviewUserDataExistingInstanceSkipsMigration(t *testing.T) {
	t.Run("unmigrated target uses isolated fallback without creating dirs", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "live-old-instance", time.Now())

		target := filepath.Join(cacheDir, "reims-go", "webview2")
		want := filepath.Join(cacheDir, "reims-go", webviewFallbackDirName)
		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:        cacheDir,
			configDir:       roamingDir,
			exeName:         "reims-go-v0.3.2-windows-amd64.exe",
			existingProcess: true,
		})
		if got != want || allowCleanup {
			t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, want)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("existing instance handoff must not create target dir; lstat err=%v", err)
		}
		if _, err := os.Lstat(want); !os.IsNotExist(err) {
			t.Fatalf("existing instance handoff must not pre-create fallback dir; lstat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
			t.Fatalf("existing instance handoff must not touch live legacy profile: %v", err)
		}
	})

	t.Run("already migrated target stays active", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		target := filepath.Join(cacheDir, "reims-go", "webview2")
		makeFakeWebviewProfile(t, target, "already-migrated", time.Now())

		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:        cacheDir,
			configDir:       roamingDir,
			exeName:         "reims-go-v0.3.2-windows-amd64.exe",
			existingProcess: true,
		})
		if got != target || allowCleanup {
			t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, target)
		}
	})
}

func holdNamedMutex(t *testing.T, name string) {
	t.Helper()
	acquired := make(chan error, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ptr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			acquired <- err
			return
		}
		h, err := windows.CreateMutex(nil, true, ptr)
		if err != nil {
			acquired <- err
			return
		}
		defer windows.CloseHandle(h)
		acquired <- nil
		<-release
		_ = windows.ReleaseMutex(h)
	}()
	if err := <-acquired; err != nil {
		t.Fatalf("holdNamedMutex(%q): %v", name, err)
	}
	t.Cleanup(func() {
		close(release)
		<-done
	})
}

func TestPrepareWebviewUserDataMigrationLockTimeoutFallsBack(t *testing.T) {
	origTimeout := webviewMigrateLockTimeout
	t.Cleanup(func() { webviewMigrateLockTimeout = origTimeout })
	webviewMigrateLockTimeout = 20 * time.Millisecond

	t.Run("unmigrated target uses isolated fallback on lock timeout", func(t *testing.T) {
		lockName := fmt.Sprintf("reims-go-migrate-timeout-unmigrated-%d-%d", os.Getpid(), time.Now().UnixNano())
		holdNamedMutex(t, lockName)

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
		makeFakeWebviewProfile(t, legacy, "waiting-for-migrator", time.Now())

		target := filepath.Join(cacheDir, "reims-go", "webview2")
		want := filepath.Join(cacheDir, "reims-go", webviewFallbackDirName)
		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:        cacheDir,
			configDir:       roamingDir,
			exeName:         "reims-go-v0.3.2-windows-amd64.exe",
			migrateLockName: lockName,
		})
		if got != want || allowCleanup {
			t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, want)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("lock timeout must not create target dir; lstat err=%v", err)
		}
		if _, err := os.Lstat(want); !os.IsNotExist(err) {
			t.Fatalf("lock timeout must not pre-create fallback dir; lstat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
			t.Fatalf("lock timeout must not touch legacy profile: %v", err)
		}
	})

	t.Run("already migrated target stays active on lock timeout", func(t *testing.T) {
		lockName := fmt.Sprintf("reims-go-migrate-timeout-migrated-%d-%d", os.Getpid(), time.Now().UnixNano())
		holdNamedMutex(t, lockName)

		root := t.TempDir()
		cacheDir := filepath.Join(root, "local")
		roamingDir := filepath.Join(root, "roaming")
		target := filepath.Join(cacheDir, "reims-go", "webview2")
		makeFakeWebviewProfile(t, target, "already-migrated", time.Now())

		got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
			cacheDir:        cacheDir,
			configDir:       roamingDir,
			exeName:         "reims-go-v0.3.2-windows-amd64.exe",
			migrateLockName: lockName,
		})
		if got != target || allowCleanup {
			t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, target)
		}
	})
}

func TestHasWailsSingleInstanceMutex(t *testing.T) {
	id := fmt.Sprintf("reims-go-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	if hasWailsSingleInstanceMutex(id) {
		t.Fatalf("expected mutex for %q to be absent initially", id)
	}
	namePtr, err := windows.UTF16PtrFromString("wails-app-" + id + "sim")
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateMutex(nil, false, namePtr)
	if err != nil {
		t.Fatalf("CreateMutex failed: %v", err)
	}
	if !hasWailsSingleInstanceMutex(id) {
		_ = windows.CloseHandle(h)
		t.Fatalf("expected mutex for %q to be detected while held", id)
	}
	_ = windows.CloseHandle(h)
	if hasWailsSingleInstanceMutex(id) {
		t.Fatalf("expected mutex for %q to vanish after close", id)
	}
}

func TestPrepareWebviewUserDataDevBuildIsolation(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "local")
	roamingDir := filepath.Join(root, "roaming")
	legacy := filepath.Join(roamingDir, "reims-go-v0.3.1-windows-amd64.exe")
	makeFakeWebviewProfile(t, legacy, "prod-profile", time.Now())

	got, allowCleanup := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-dev.exe",
		devBuild:  true,
	})
	want := filepath.Join(cacheDir, "reims-go", "webview2-dev")
	if got != want || allowCleanup {
		t.Fatalf("got (%q, %v), want (%q, false)", got, allowCleanup, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("expected dev target dir %q to exist: %v", want, err)
	}
	if _, err := os.Lstat(filepath.Join(want, webviewProfileDirName)); !os.IsNotExist(err) {
		t.Fatalf("dev build must not migrate production legacy profile; lstat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(cacheDir, "reims-go", "webview2")); !os.IsNotExist(err) {
		t.Fatalf("dev build must not create production webview2 dir; lstat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(legacy, webviewProfileDirName)); err != nil {
		t.Fatalf("dev build must not touch production legacy profile: %v", err)
	}
}
