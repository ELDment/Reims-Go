//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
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

	got := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	want := filepath.Join(cacheDir, "reims-go", "webview2")
	if got != want {
		t.Fatalf("prepareWebviewUserDataWithPaths = %q, want %q", got, want)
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

	got := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})
	if got != target {
		t.Fatalf("got %q, want %q", got, target)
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

	prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go-v0.3.2-windows-amd64.exe",
	})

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

	target := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:  cacheDir,
		configDir: roamingDir,
		exeName:   "reims-go.exe",
	})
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

	got := prepareWebviewUserDataWithPaths(webviewPaths{
		cacheDir:     cacheDir,
		configDir:    roamingDir,
		locationFile: locFile,
		exeName:      "reims-go-v0.3.2-windows-amd64.exe",
		firstRun:     true,
	})
	want := filepath.Join(filepath.Dir(locFile), "webview2")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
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
	dstProfile := filepath.Join(dstWrap, webviewProfileDirName)
	if err := copyWebviewProfileAtomically(srcProfile, dstProfile, dstWrap); err != nil {
		t.Fatalf("copyWebviewProfileAtomically failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dstProfile, "Default", "Local Storage", "leveldb", "marker.txt"))
	if err != nil || string(raw) != "cross-volume" {
		t.Fatalf("copied marker = %q, err = %v", string(raw), err)
	}
	entries, err := os.ReadDir(dstWrap)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != webviewProfileDirName {
		t.Fatalf("unexpected entries in target dir after copy: %v", entries)
	}
}
