//go:build windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Nwflower/reims-go/internal/cli"
	"github.com/Nwflower/reims-go/internal/selfupdate"
	"golang.org/x/sys/windows"
)

const (
	webviewProfileDirName = "EBWebView"
	webviewMigratePrefix  = ".migrate-ebwebview-"
)

var (
	webviewRetryDelays = []time.Duration{
		100 * time.Millisecond,
		150 * time.Millisecond,
		250 * time.Millisecond,
		400 * time.Millisecond,
		600 * time.Millisecond,
		1000 * time.Millisecond,
	}
	webviewRenameFn = os.Rename
)

type webviewPaths struct {
	cacheDir        string
	configDir       string
	locationFile    string
	exeName         string
	firstRun        bool
	devBuild        bool
	existingProcess bool
	migrateLockName string
}

func isDevWebviewBuild() bool {
	return errors.Is(selfupdate.Supported(), selfupdate.ErrDevBuild)
}

func hasExistingDesktopInstance(instanceID string) bool {
	if cli.DesktopWindowPID() != 0 {
		return true
	}
	return hasWailsSingleInstanceMutex(instanceID)
}

func hasWailsSingleInstanceMutex(instanceID string) bool {
	if instanceID == "" {
		return false
	}
	lockName, err := windows.UTF16PtrFromString("wails-app-" + instanceID + "sim")
	if err != nil {
		return false
	}
	h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, lockName)
	if err == nil {
		_ = windows.CloseHandle(h)
		return true
	}
	return errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func currentWebviewPaths(firstRun bool) webviewPaths {
	cacheDir, _ := os.UserCacheDir()
	configDir, _ := os.UserConfigDir()
	exeName := ""
	if exe, err := os.Executable(); err == nil {
		exeName = filepath.Base(exe)
	}
	dev := isDevWebviewBuild()
	migrateLockName := ""
	if !firstRun && !dev && cli.InstanceID != "" {
		migrateLockName = cli.InstanceID + "-webview-migrate"
	}
	return webviewPaths{
		cacheDir:        cacheDir,
		configDir:       configDir,
		locationFile:    strings.TrimSpace(os.Getenv("REIMS_GO_LOCATION_FILE")),
		exeName:         exeName,
		firstRun:        firstRun,
		devBuild:        dev,
		existingProcess: !firstRun && hasExistingDesktopInstance(cli.InstanceID),
		migrateLockName: migrateLockName,
	}
}

func prepareWebviewUserData(firstRun bool) (string, bool) {
	return prepareWebviewUserDataWithPaths(currentWebviewPaths(firstRun))
}

func prepareWebviewUserDataWithPaths(p webviewPaths) (string, bool) {
	target := resolveWebviewUserDataPath(p)
	if target == "" {
		return "", false
	}
	if p.existingProcess {
		return target, false
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", false
	}
	if p.firstRun || p.devBuild || p.configDir == "" {
		return target, false
	}
	activePath, allowCleanup := target, false
	withWebviewMigrationLock(p.migrateLockName, func() {
		activePath, allowCleanup = migrateLegacyWebviewProfile(p.configDir, target, p.exeName)
	})
	return activePath, allowCleanup
}

func resolveWebviewUserDataPath(p webviewPaths) string {
	if p.firstRun {
		if p.locationFile == "" {
			return ""
		}
		absLoc, err := filepath.Abs(p.locationFile)
		if err != nil {
			return ""
		}
		return filepath.Join(filepath.Dir(absLoc), "webview2")
	}
	leaf := "webview2"
	if p.devBuild {
		leaf = "webview2-dev"
	}
	if cacheDir := strings.TrimSpace(p.cacheDir); cacheDir != "" && filepath.IsAbs(cacheDir) {
		return filepath.Join(cacheDir, "reims-go", leaf)
	}
	if configDir := strings.TrimSpace(p.configDir); configDir != "" && filepath.IsAbs(configDir) {
		return filepath.Join(configDir, "reims-go", leaf)
	}
	return ""
}

func cleanupLegacyWebviewData(firstRun bool, activeDataPath string) {
	if firstRun || isDevWebviewBuild() || strings.TrimSpace(activeDataPath) == "" {
		return
	}
	p := currentWebviewPaths(false)
	if p.configDir == "" {
		return
	}
	cleanupLegacyWebviewDataDirs(p.configDir, activeDataPath, p.exeName)
}

func cleanupLegacyWebviewDataDirs(roamingDir, activeDataPath, exeName string) {
	entries, err := os.ReadDir(roamingDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !isLegacyWebviewDirName(name, exeName) {
			continue
		}
		dir := filepath.Join(roamingDir, name)
		if samePath(dir, activeDataPath) || !isRealDir(dir) || !isWebviewOnlyDir(dir) {
			continue
		}
		_ = os.RemoveAll(dir)
	}
}

func withWebviewMigrationLock(mutexName string, fn func()) {
	if mutexName == "" {
		fn()
		return
	}
	namePtr, err := windows.UTF16PtrFromString(mutexName)
	if err != nil {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	h, err := windows.CreateMutex(nil, false, namePtr)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return
	}
	defer windows.CloseHandle(h)
	event, err := windows.WaitForSingleObject(h, 15_000)
	if err != nil || (event != windows.WAIT_OBJECT_0 && event != windows.WAIT_ABANDONED) {
		return
	}
	defer func() { _ = windows.ReleaseMutex(h) }()
	fn()
}

func migrateLegacyWebviewProfile(roamingDir, targetDir, exeName string) (string, bool) {
	dstProfile := filepath.Join(targetDir, webviewProfileDirName)
	if _, err := os.Lstat(dstProfile); err == nil {
		return targetDir, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return targetDir, false
	}
	cleanupStaleMigrationDirs(targetDir)

	candDir, srcProfile := findNewestLegacyWebviewProfile(roamingDir, targetDir, exeName)
	if srcProfile == "" {
		return targetDir, true
	}
	if err := renameWithSharingRetry(srcProfile, dstProfile); err == nil {
		// Remove the legacy wrapper directory only if moving EBWebView left it empty.
		_ = os.Remove(candDir)
		return targetDir, true
	} else if errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		if copyErr := copyWebviewProfileAtomically(srcProfile, dstProfile, targetDir); copyErr == nil {
			return targetDir, true
		}
	}
	if _, statErr := os.Lstat(dstProfile); statErr == nil {
		return targetDir, false
	}
	return candDir, false
}

func cleanupStaleMigrationDirs(targetDir string) {
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), webviewMigratePrefix) {
			_ = os.RemoveAll(filepath.Join(targetDir, entry.Name()))
		}
	}
}

func findNewestLegacyWebviewProfile(roamingDir, targetDir, exeName string) (string, string) {
	entries, err := os.ReadDir(roamingDir)
	if err != nil {
		return "", ""
	}
	var bestCand, bestProfile string
	var bestMod time.Time
	for _, entry := range entries {
		name := entry.Name()
		if !isLegacyWebviewDirName(name, exeName) {
			continue
		}
		dir := filepath.Join(roamingDir, name)
		if samePath(dir, targetDir) || !isRealDir(dir) {
			continue
		}
		profile := findRealChildDir(dir, webviewProfileDirName)
		if profile == "" {
			continue
		}
		mod := webviewProfileModTime(profile)
		if bestProfile == "" || mod.After(bestMod) || (mod.Equal(bestMod) && strings.EqualFold(name, exeName)) {
			bestCand = dir
			bestProfile = profile
			bestMod = mod
		}
	}
	return bestCand, bestProfile
}

func webviewProfileModTime(profileDir string) time.Time {
	candidates := []string{
		filepath.Join(profileDir, "Local State"),
		filepath.Join(profileDir, "Default", "Preferences"),
		filepath.Join(profileDir, "Default", "Local Storage", "leveldb"),
		profileDir,
	}
	var newest time.Time
	for _, path := range candidates {
		if fi, err := os.Lstat(path); err == nil && !isReparsePoint(fi) {
			if fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
		}
	}
	return newest
}

func isLegacyWebviewDirName(name, exeName string) bool {
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".exe") {
		return false
	}
	if lower == "reims-go.exe" ||
		strings.HasPrefix(lower, "reims-go-") ||
		strings.HasPrefix(lower, "reims-go ") ||
		strings.HasPrefix(lower, "reims-go(") {
		return true
	}
	return exeName != "" && strings.EqualFold(name, exeName)
}

func isWebviewOnlyDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		return false
	}
	if !strings.EqualFold(entries[0].Name(), webviewProfileDirName) {
		return false
	}
	return isRealDir(filepath.Join(dir, entries[0].Name()))
}

func findRealChildDir(parent, wantName string) string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), wantName) {
			full := filepath.Join(parent, entry.Name())
			if isRealDir(full) {
				return full
			}
			return ""
		}
	}
	return ""
}

func isRealDir(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || isReparsePoint(fi) {
		return false
	}
	return true
}

func isReparsePoint(fi os.FileInfo) bool {
	data, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) {
		return true
	}
	fiA, errA := os.Lstat(a)
	fiB, errB := os.Lstat(b)
	return errA == nil && errB == nil && os.SameFile(fiA, fiB)
}

func retryOnSharingLock(op func() error) error {
	err := op()
	for _, delay := range webviewRetryDelays {
		if err == nil || !isTransientLockError(err) {
			return err
		}
		time.Sleep(delay)
		err = op()
	}
	return err
}

func renameWithSharingRetry(src, dst string) error {
	return retryOnSharingLock(func() error {
		return webviewRenameFn(src, dst)
	})
}

func openWithSharingRetry(path string) (*os.File, error) {
	var file *os.File
	err := retryOnSharingLock(func() error {
		f, openErr := os.Open(path)
		if openErr != nil {
			return openErr
		}
		file = f
		return nil
	})
	return file, err
}

func isTransientLockError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

func copyWebviewProfileAtomically(src, dst, targetDir string) error {
	staging, err := os.MkdirTemp(targetDir, webviewMigratePrefix+"*")
	if err != nil {
		return err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = os.RemoveAll(staging)
		}
	}()
	if err := copyDirTree(src, staging); err != nil {
		return err
	}
	if err := renameWithSharingRetry(staging, dst); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func copyDirTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, srcPath)
		if err != nil || rel == "." {
			return err
		}
		fi, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || isReparsePoint(fi) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dstPath := filepath.Join(dstRoot, rel)
		if fi.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		return copyFile(srcPath, dstPath, fi.Mode().Perm())
	})
}

func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := openWithSharingRetry(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
