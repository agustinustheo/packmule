package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Fixed identifiers let macOS recognize a repeat installation as the same profile.
const sharingProfile = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
 <key>PayloadType</key><string>Configuration</string>
 <key>PayloadVersion</key><integer>1</integer>
 <key>PayloadScope</key><string>System</string>
 <key>PayloadIdentifier</key><string>run.packmule.sharing</string>
 <key>PayloadUUID</key><string>31F87782-49D1-49D9-86B1-9E20BE411101</string>
 <key>PayloadDisplayName</key><string>Packmule Sharing Restrictions</string>
 <key>PayloadDescription</key><string>Disable Handoff, Universal Control and AirDrop for all users of this Mac.</string>
 <key>PayloadContent</key>
 <array><dict>
  <key>PayloadType</key><string>com.apple.applicationaccess</string>
  <key>PayloadVersion</key><integer>1</integer>
  <key>PayloadIdentifier</key><string>run.packmule.sharing.restrictions</string>
  <key>PayloadUUID</key><string>D728D238-E9AB-4037-9314-42076D5EF51D</string>
  <key>PayloadDisplayName</key><string>Sharing Restrictions</string>
  <key>allowActivityContinuation</key><false/>
  <key>allowUniversalControl</key><false/>
  <key>allowAirDrop</key><false/>
 </dict></array>
</dict>
</plist>
`

func (a *app) cmdDisableSharing(ctx context.Context, args []string) (int, error) {
	fs := newFlags("disable-sharing", "disable-sharing [--print]")
	printOnly := fs.Bool("print", false, "print the macOS profile without opening it")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	if fs.NArg() != 0 {
		return 2, fmt.Errorf("usage: packmule disable-sharing [--print]")
	}
	if *printOnly {
		_, err := fmt.Fprint(a.stdout, sharingProfile)
		return 0, err
	}
	if runtime.GOOS != "darwin" {
		return 1, fmt.Errorf("disable-sharing requires macOS 13 or later. Use --print to inspect the profile")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return 1, err
	}
	dir := filepath.Join(cache, "packmule")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 1, err
	}
	path := filepath.Join(dir, "sharing.mobileconfig")
	if err := os.WriteFile(path, []byte(sharingProfile), 0600); err != nil {
		return 1, err
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/open", path).CombinedOutput(); err != nil {
		return 1, fmt.Errorf("opening %s: %w %s", path, err, out)
	}
	fmt.Fprintln(a.stdout, "Review and install Packmule Sharing Restrictions in System Settings → General → Device Management. Installation disables Handoff, Universal Control and AirDrop for all users. Remove the profile there to undo these restrictions.")
	return 0, nil
}
