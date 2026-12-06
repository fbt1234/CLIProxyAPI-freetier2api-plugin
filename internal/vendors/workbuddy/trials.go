package workbuddy

// 试用模型（活动模型）的到期处理。
//
// 上游 /v3/config 的 ModelTrialBanner 只给 trialDays 与 firstUseTimeKey，
// 不带任何时间戳：官方客户端在本地记录「用户第一次使用该模型」的时刻，
// trialDays 之后自行收起横幅。插件不记录的话，试用早已结束的模型会一直
// 留在模型清单里（控制台可见、宿主注册也有），直到调用时才被上游拒绝。
//
// 这里按同样的语义实现：第一次真正发起该模型的对话时落盘，之后到期就
// 从探测结果里剔除。从未使用过的试用模型不设时钟——试用期本来就从首次
// 使用开始算，提前隐藏会把还能用的试用额度藏掉。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const trialStateFile = "trial_use.json"

// trialState 是落盘的模型级状态，键为 realm|model。
type trialState struct {
	FirstUse map[string]string `json:"first_use"`
	// Blocked 记录上游明确说「没有这个模型」（11102）的时刻。
	// 试用模型在活动结束后上游仍会继续下发横幅，只有调用时才报错；
	// 落盘后重启不会把已经确认下线的模型重新放出来。
	Blocked map[string]string `json:"blocked"`
}

// sharedTrial 让同一状态目录下的所有 runtime 共用一份记录。
//
// CN 与 GLOBAL 是两个独立适配器、各自持有 runtime，但落盘路径相同；
// 各自缓存一份内存副本会互相覆盖（实测 CN 的隔离记录被 GLOBAL 的下一次
// 写入抹掉），因此按路径共享。
var sharedTrial sync.Map // path -> *trialStore

// trialFor 返回当前 runtime 对应的记录存储。
//
// 状态目录未配置时退回 runtime 自带的本地存储，测试与只读部署不受影响。
func (r *runtime) trialFor() *trialStore {
	path := r.trialStatePath()
	if path == "" {
		return &r.trial
	}
	if existing, okExisting := sharedTrial.Load(path); okExisting {
		return existing.(*trialStore)
	}
	actual, _ := sharedTrial.LoadOrStore(path, &trialStore{})
	return actual.(*trialStore)
}

// trialStore 是首次使用与 11102 隔离的落盘存储。
type trialStore struct {
	mu     sync.Mutex
	state  trialState
	loaded bool
}

func trialKey(realm, model string) string {
	return string(NormalizeRegion(realm)) + "|" + strings.ToLower(strings.TrimSpace(model))
}

// loadLocked 首次访问时读盘；文件缺失或损坏都按空记录处理。
func (s *trialStore) loadLocked(path string) {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.state.FirstUse == nil {
		s.state.FirstUse = map[string]string{}
	}
	if s.state.Blocked == nil {
		s.state.Blocked = map[string]string{}
	}
	if path == "" {
		return
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return
	}
	var parsed trialState
	if errJSON := json.Unmarshal(raw, &parsed); errJSON != nil {
		return
	}
	if parsed.FirstUse != nil {
		s.state.FirstUse = parsed.FirstUse
	}
	if parsed.Blocked != nil {
		s.state.Blocked = parsed.Blocked
	}
}

// note 记录一次使用；已存在则保持最早的时刻。
func (s *trialStore) note(path, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked(path)
	if _, exists := s.state.FirstUse[key]; exists {
		return
	}
	s.state.FirstUse[key] = time.Now().UTC().Format(time.RFC3339)
	s.saveLocked(path)
}

// firstUse 返回首次使用时刻；没有记录时 ok=false。
func (s *trialStore) firstUse(path, key string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked(path)
	raw, exists := s.state.FirstUse[key]
	if !exists {
		return time.Time{}, false
	}
	at, errParse := time.Parse(time.RFC3339, raw)
	if errParse != nil {
		return time.Time{}, false
	}
	return at, true
}

// noteBlocked 记录一次 11102 并落盘。
func (s *trialStore) noteBlocked(path, key string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked(path)
	s.state.Blocked[key] = at.UTC().Format(time.RFC3339)
	s.saveLocked(path)
}

// blockedAt 返回隔离时刻；没有记录时 ok=false。
func (s *trialStore) blockedAt(path, key string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked(path)
	raw, exists := s.state.Blocked[key]
	if !exists {
		return time.Time{}, false
	}
	at, errParse := time.Parse(time.RFC3339, raw)
	if errParse != nil {
		return time.Time{}, false
	}
	return at, true
}

// snapshotBlocked 返回当前全部隔离记录（用于启动时预热内存表）。
func (s *trialStore) snapshotBlocked(path string) map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked(path)
	out := make(map[string]time.Time, len(s.state.Blocked))
	for key, raw := range s.state.Blocked {
		if at, errParse := time.Parse(time.RFC3339, raw); errParse == nil {
			out[key] = at
		}
	}
	return out
}

// saveLocked 原子写盘：先写临时文件再 rename，避免半截 JSON。
func (s *trialStore) saveLocked(path string) {
	if path == "" {
		return
	}
	if errMkdir := os.MkdirAll(filepath.Dir(path), 0o700); errMkdir != nil {
		return
	}
	raw, errJSON := json.Marshal(s.state)
	if errJSON != nil {
		return
	}
	tmp := path + ".tmp"
	if errWrite := os.WriteFile(tmp, raw, 0o600); errWrite != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// trialStatePath 返回记录文件路径（状态目录未配置时为空，表示不落盘）。
func (r *runtime) trialStatePath() string {
	dir := strings.TrimSpace(r.env.Settings().StateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, trialStateFile)
}

// noteTrialUse 记录某个模型在某个域上的首次使用时刻。
func (r *runtime) noteTrialUse(realm, model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	r.trialFor().note(r.trialStatePath(), trialKey(realm, model))
}

// trialExpired 判断试用模型是否已过 trialDays（从首次使用起算）。
//
// 没有使用记录时返回 false：试用期尚未开始，模型应当继续可见。
func (r *runtime) trialExpired(realm, model string, days int) bool {
	if days <= 0 {
		return false
	}
	firstUse, okFirst := r.trialFor().firstUse(r.trialStatePath(), trialKey(realm, model))
	if !okFirst {
		return false
	}
	return time.Now().After(firstUse.AddDate(0, 0, days))
}

// registerTrialModel 记录目录里出现过的试用模型。
//
// 只用于决定 11102 的隔离时长：试用模型一旦被上游判死，按活动周期隔离，
// 而不是 24 小时后重新出现在清单里。
func (r *runtime) registerTrialModel(region Region, model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	r.modelMu.Lock()
	if r.trialModels == nil {
		r.trialModels = map[string]struct{}{}
	}
	r.trialModels[blockedKey(region, model)] = struct{}{}
	r.modelMu.Unlock()
}

// hydrateBlockedLocked 首次过滤前把磁盘上的隔离表并入内存（调用方持 modelMu）。
func (r *runtime) hydrateBlockedLocked() {
	if r.blockedLoaded {
		return
	}
	r.blockedLoaded = true
	if r.blockedModels == nil {
		r.blockedModels = map[string]time.Time{}
	}
	for key, at := range r.trialFor().snapshotBlocked(r.trialStatePath()) {
		if prev, exists := r.blockedModels[key]; !exists || at.After(prev) {
			r.blockedModels[key] = at
		}
	}
}
