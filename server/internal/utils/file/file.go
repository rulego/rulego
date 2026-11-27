package file

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rulego/rulego/server/utils"
)

// WriteFileAtomic 原子写文件：同目录临时文件 + Sync + Rename。
// 实现在公开的 server/utils.WriteFileAtomic，嵌入方与内置实现共用
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return utils.WriteFileAtomic(path, data, perm)
}

// WithTimestamp 包含文件路径和解析出的时间戳
type WithTimestamp struct {
	Path      string
	Timestamp time.Time
}

// SortFilesByTimestamp 解析文件列表中的时间戳，返回按时间戳排序的文件列表
func SortFilesByTimestamp(files []string) []WithTimestamp {
	var fileWithTimestamps []WithTimestamp
	for _, f := range files {
		timestamp, err := parseTimestampFromFilename(f)
		if err != nil {
			timestamp = time.Now()
		}
		fileWithTimestamps = append(fileWithTimestamps, WithTimestamp{Path: f, Timestamp: timestamp})
	}
	sort.Sort(ByTimestamp(fileWithTimestamps))
	return fileWithTimestamps
}

func parseTimestampFromFilename(filename string) (time.Time, error) {
	lastPart := filepath.Base(filename)
	timestampStr := strings.Split(lastPart, "_")[0]
	return time.Parse("20060102150405000", timestampStr)
}

// ByTimestamp 实现 sort.Interface 接口
type ByTimestamp []WithTimestamp

func (f ByTimestamp) Len() int           { return len(f) }
func (f ByTimestamp) Swap(i, j int)      { f[i], f[j] = f[j], f[i] }
func (f ByTimestamp) Less(i, j int) bool { return f[i].Timestamp.After(f[j].Timestamp) }
