//go:build !windows

package main

import (
	"github.com/Nwflower/reims-go/internal/app"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

func wailsWindowsOptions(app.Lifecycle, string) *windows.Options { return nil }

func prepareWebviewUserData(bool, bool) (string, bool) { return "", false }

func cleanupLegacyWebviewData(bool, string) {}
