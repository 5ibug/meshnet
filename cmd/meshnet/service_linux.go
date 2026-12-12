package main

import (
	"fmt"
	"os"
	"os/exec"
)

const systemdUnit = "/etc/systemd/system/meshnet.service"

const unitTemplate = `[Unit]
Description=MeshNet client
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=%s up --service
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`

func serviceInstalled() bool {
	_, err := os.Stat(systemdUnit)
	return err == nil
}

func installService(exe string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("没有找到 systemctl（目前只支持 systemd）")
	}
	if err := installBinary(exe); err != nil {
		return err
	}
	if err := os.WriteFile(systemdUnit, []byte(fmt.Sprintf(unitTemplate, installedBin)), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "meshnet"}, {"restart", "meshnet"}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %v: %v: %s", args, err, out)
		}
	}
	fmt.Println("服务日志：journalctl -u meshnet -f")
	return nil
}

func uninstallService() error {
	if !serviceInstalled() {
		return fmt.Errorf("没有安装系统服务")
	}
	exec.Command("systemctl", "disable", "--now", "meshnet").Run()
	if err := os.Remove(systemdUnit); err != nil {
		return err
	}
	exec.Command("systemctl", "daemon-reload").Run()
	return nil
}
