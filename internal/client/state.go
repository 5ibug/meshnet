package client

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/5ibug/meshnet/internal/key"
)

// State 是客户端本地保存的状态。私钥保存在这里，文件权限 0600。
type State struct {
	Server     string      `json:"server"`
	User       string      `json:"user"`
	PrivateKey key.Private `json:"private_key"`
	Token      string      `json:"token"`
	// Disconnected 表示用户主动断开（meshnet down / 界面上点"断开"），后台服务不自动连接。
	Disconnected bool `json:"disconnected,omitempty"`
	// OperatorUID 是除 root 外允许通过本地接口控制客户端的本机用户（macOS / Linux），0 表示没有。
	OperatorUID int `json:"operator_uid,omitempty"`
	// AdvertiseRoutes 是本机申请为其他设备转发的局域网网段（子网路由），需要在网页上批准后生效。
	AdvertiseRoutes []netip.Prefix `json:"advertise_routes,omitempty"`
	// NoAcceptRoutes 为 true 时不使用其他设备转发的网段。
	NoAcceptRoutes bool `json:"no_accept_routes,omitempty"`
	// AutoUpdate 为 true 时后台服务发现新版本后自动安装。
	AutoUpdate bool `json:"auto_update,omitempty"`
	// MachineID 是系统没有机器 ID 时生成的随机设备标识（见 machineid.go）。
	MachineID string `json:"machine_id,omitempty"`
}

// DefaultStatePath 返回默认状态文件路径。
// 客户端以 root/管理员身份运行，状态放在系统级目录：
//
//	macOS:   /Library/Application Support/MeshNet/state.json
//	Linux:   /var/lib/meshnet/state.json
//	Windows: %ProgramData%\MeshNet\state.json
func DefaultStatePath() string { return systemStatePath }

func LoadState(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *State) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
