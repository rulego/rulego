// Package utils 面向嵌入方的小工具：模块自带路由/存储时需要的基础函数，
// 从 internal 提升出来，嵌入方与内置实现共用同一份语义。
package utils

import (
	"os"
	"path/filepath"
	"strings"
)

// MaskedValue GET 脱敏返回的占位值；POST 收到该值时视为「保持原值」不落库
const MaskedValue = "******"

// IsSafeId 宽松校验资源 ID 可作文件名：拒绝路径分隔符与 ".." 段，允许点号。
// REST 入口的严格版在 internal/constants.IsValidId（额外拒绝点号）
func IsSafeId(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	return !strings.ContainsAny(id, "/\\") && !strings.Contains(id, "..")
}

// WriteFileAtomic 原子写文件：同目录临时文件 + Sync + Rename。
// 崩溃时刻目标文件只可能是旧内容或完整新内容，不会留下半写状态
// （直接 O_TRUNC 写在断电/崩溃时会损坏 index/DSL 等无法自愈的文件）。
func WriteFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	// CreateTemp 创建的文件固定 0600，rename 前恢复调用方期望的权限
	if err = os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
