// Package catalog 保存各供应商最近一次**成功**拉到的模型清单，作为上游抖动时的兜底。
//
// 为什么要有它：内置硬编码清单是编译期快照，上游一改模型名/下线旧模型，它就从
// 「兜底」变成「误导」——继续发旧 ID 会被上游以 "model not registered" 拒掉，
// 而写死的新 ID 又会在下一轮改动里再次过期。唯一不会过期的数据源是上游自己。
//
// 所以兜底只保留一份「上次真的从上游拿到的东西」，落盘在状态目录里：
//
//	<StateDir>/models/<vendor>.json
//
// 首次运行且上游不可用时没有快照，调用方应返回空清单而不是编造模型。
package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"freetier2api-plugin/internal/logger"
)

// snapshot 是落盘格式。
type snapshot struct {
	Vendor    string          `json:"vendor"`
	FetchedAt time.Time       `json:"fetched_at"`
	Models    json.RawMessage `json:"models"`
}

var (
	mu  sync.RWMutex
	dir string
)

// Configure 设置快照根目录。空串表示禁用落盘（读取永远返回 false）。
func Configure(stateDir string) {
	mu.Lock()
	defer mu.Unlock()
	if stateDir == "" {
		dir = ""
		return
	}
	dir = filepath.Join(stateDir, "models")
}

// Dir 返回快照目录（测试与诊断用）。
func Dir() string {
	mu.RLock()
	defer mu.RUnlock()
	return dir
}

func path(vendor string) string {
	mu.RLock()
	root := dir
	mu.RUnlock()
	if root == "" || vendor == "" {
		return ""
	}
	return filepath.Join(root, vendor+".json")
}

// Save 把一次成功拉取的清单落盘。失败只记日志：缓存写不进去不该影响对话。
func Save(vendor string, models any) {
	target := path(vendor)
	if target == "" {
		return
	}
	raw, errMarshal := json.Marshal(models)
	if errMarshal != nil {
		logger.Debug("catalog：序列化 %s 模型快照失败：%v", vendor, errMarshal)
		return
	}
	payload, errSnapshot := json.Marshal(snapshot{Vendor: vendor, FetchedAt: time.Now().UTC(), Models: raw})
	if errSnapshot != nil {
		logger.Debug("catalog：封装 %s 模型快照失败：%v", vendor, errSnapshot)
		return
	}
	if errDir := os.MkdirAll(filepath.Dir(target), 0o755); errDir != nil {
		logger.Debug("catalog：创建模型快照目录失败：%v", errDir)
		return
	}
	tmp := target + ".tmp"
	if errWrite := os.WriteFile(tmp, payload, 0o644); errWrite != nil {
		logger.Debug("catalog：写入 %s 模型快照失败：%v", vendor, errWrite)
		return
	}
	if errRename := os.Rename(tmp, target); errRename != nil {
		logger.Debug("catalog：落位 %s 模型快照失败：%v", vendor, errRename)
		_ = os.Remove(tmp)
	}
}

// Load 把上次成功拉取的清单解到 out，返回是否命中。
//
// 只做读：不校验时效。模型清单过期仍是「上游曾经这么说过」的事实，
// 比编译期常量更接近真相；时效由调用方的拉取重试节奏决定。
func Load(vendor string, out any) bool {
	target := path(vendor)
	if target == "" || out == nil {
		return false
	}
	raw, errRead := os.ReadFile(target)
	if errRead != nil {
		return false
	}
	var snap snapshot
	if errUnmarshal := json.Unmarshal(raw, &snap); errUnmarshal != nil {
		logger.Debug("catalog：%s 模型快照损坏：%v", vendor, errUnmarshal)
		return false
	}
	if len(snap.Models) == 0 {
		return false
	}
	if errModels := json.Unmarshal(snap.Models, out); errModels != nil {
		logger.Debug("catalog：%s 模型快照结构不匹配：%v", vendor, errModels)
		return false
	}
	return true
}

// LoadedAt 返回快照的落盘时刻，未命中时返回零值。
func LoadedAt(vendor string) time.Time {
	target := path(vendor)
	if target == "" {
		return time.Time{}
	}
	raw, errRead := os.ReadFile(target)
	if errRead != nil {
		return time.Time{}
	}
	var snap snapshot
	if errUnmarshal := json.Unmarshal(raw, &snap); errUnmarshal != nil {
		return time.Time{}
	}
	return snap.FetchedAt
}
