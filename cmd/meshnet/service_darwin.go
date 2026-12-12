package main

import (
	"fmt"
	"os"
	"os/exec"
)

const (
	launchdLabel = "net.meshnet.client"
	launchdPlist = "/Library/LaunchDaemons/" + launchdLabel + ".plist"
	serviceLog   = "/var/log/meshnet.log"
)

const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>up</string>
		<string>--service</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>10</integer>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`

func serviceInstalled() bool {
	_, err := os.Stat(launchdPlist)
	return err == nil
}

func installService(exe string) error {
	if err := installBinary(exe); err != nil {
		return err
	}
	plist := fmt.Sprintf(plistTemplate, launchdLabel, installedBin, serviceLog, serviceLog)
	if err := os.WriteFile(launchdPlist, []byte(plist), 0o644); err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", "system/"+launchdLabel).Run() // 已安装时先卸载旧的
	if out, err := exec.Command("launchctl", "bootstrap", "system", launchdPlist).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	fmt.Printf("服务日志：%s\n", serviceLog)
	return nil
}

func uninstallService() error {
	if !serviceInstalled() {
		return fmt.Errorf("没有安装系统服务")
	}
	exec.Command("launchctl", "bootout", "system/"+launchdLabel).Run()
	return os.Remove(launchdPlist)
}
