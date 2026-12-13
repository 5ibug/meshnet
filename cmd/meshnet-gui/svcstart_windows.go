package main

import (
	"errors"

	"golang.org/x/sys/windows"
)

// startService 在后台服务已安装、但没有运行时直接启动它。服务允许本机登录的用户启动
// （见 meshnet 的 serviceSDDL），不需要管理员授权；旧版本安装的服务没有这个权限，会启动失败。
// 返回 "starting"（正在运行或正在启动，稍等即可）、"stopped"（已安装但启动不了）或 ""（没有安装）。
func startService() (string, error) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", err
	}
	defer windows.CloseServiceHandle(m)
	name := windows.StringToUTF16Ptr("MeshNet")
	s, err := windows.OpenService(m, name, windows.SERVICE_QUERY_STATUS|windows.SERVICE_START)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// 没有启动权限（旧版本安装的服务），只能查询状态
		s, err = windows.OpenService(m, name, windows.SERVICE_QUERY_STATUS)
	}
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return "", nil
		}
		return "", err
	}
	defer windows.CloseServiceHandle(s)
	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(s, &st); err != nil {
		return "", err
	}
	switch st.CurrentState {
	case windows.SERVICE_RUNNING, windows.SERVICE_START_PENDING, windows.SERVICE_STOP_PENDING:
		// 正在启动（本地接口还没准备好），或正在停止（自动更新后会重新启动）
		return "starting", nil
	}
	if err := windows.StartService(s, 0, nil); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return "stopped", err
	}
	return "starting", nil
}
