package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const DefaultURL = "http://127.0.0.1:9090"

type Backend struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

type FileConfig struct {
	Default  string    `json:"default,omitempty"`
	Backends []Backend `json:"backends"`
}

type Resolved struct {
	Backends   []Backend
	Initial    int
	ConfigPath string
}

func DefaultPath() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "sing-box-cli", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "sing-box-cli", "config.json"), nil
}

// ShortPath replaces the user's home directory prefix with ~/.
func ShortPath(p string) string {
	if p == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	rel, err := filepath.Rel(home, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return p
	}
	return "~/" + rel
}

func NormalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("地址不能为空")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("地址无效 %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("不支持的协议 %q（仅支持 http 或 https）", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("地址缺少主机名 %q", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func Load() (Resolved, error) {
	cfgPath, err := DefaultPath()
	if err != nil {
		return Resolved{}, fmt.Errorf("定位配置文件失败: %w", err)
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Resolved{ConfigPath: cfgPath}, nil
		}
		return Resolved{}, fmt.Errorf("读取配置 %s 失败: %w", cfgPath, err)
	}

	var fc FileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return Resolved{}, fmt.Errorf("解析配置 %s 失败: %w", cfgPath, err)
	}

	normFC, seen, err := normalizeFileConfig(fc)
	if err != nil {
		return Resolved{}, fmt.Errorf("配置 %s 无效: %w", cfgPath, err)
	}

	initial := 0
	if normFC.Default != "" {
		initial = seen[normFC.Default]
	}

	return Resolved{
		Backends:   normFC.Backends,
		Initial:    initial,
		ConfigPath: cfgPath,
	}, nil
}

func Save(path string, fc FileConfig) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("配置路径为空")
	}
	normFC, _, err := normalizeFileConfig(fc)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(normFC, "", "  ")
	if err != nil {
		return fmt.Errorf("编码配置失败: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建配置目录 %s 失败: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置配置权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入配置失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时配置失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("保存配置 %s 失败: %w", path, err)
	}
	cleanup = false
	return nil
}

func normalizeFileConfig(fc FileConfig) (FileConfig, map[string]int, error) {
	if len(fc.Backends) == 0 {
		return FileConfig{}, nil, errors.New("后端列表为空")
	}
	seen := make(map[string]int, len(fc.Backends))
	backends := make([]Backend, 0, len(fc.Backends))
	for i, b := range fc.Backends {
		name := strings.TrimSpace(b.Name)
		if name == "" {
			return FileConfig{}, nil, fmt.Errorf("第 %d 个后端名称为空", i+1)
		}
		if _, dup := seen[name]; dup {
			return FileConfig{}, nil, fmt.Errorf("后端名称重复 %q", name)
		}
		norm, err := NormalizeURL(b.URL)
		if err != nil {
			return FileConfig{}, nil, fmt.Errorf("后端 %q: %w", name, err)
		}
		seen[name] = i
		backends = append(backends, Backend{
			Name:   name,
			URL:    norm,
			Secret: b.Secret,
		})
	}
	def := strings.TrimSpace(fc.Default)
	if def != "" {
		if _, ok := seen[def]; !ok {
			return FileConfig{}, nil, fmt.Errorf("默认后端 %q 不存在（可选: %s）", def, joinNames(backends))
		}
	}
	return FileConfig{
		Default:  def,
		Backends: backends,
	}, seen, nil
}

func joinNames(backends []Backend) string {
	names := make([]string, len(backends))
	for i, b := range backends {
		names[i] = b.Name
	}
	return strings.Join(names, ", ")
}
