package workbuddy

import (
	"testing"
	"time"

	"freetier2api-plugin/internal/core"
)

// TestTrialExpiryUsesFirstUse 验证试用期从首次使用起算，且没有使用记录时
// 不设时钟（试用期尚未开始，模型应当继续可见）。
func TestTrialExpiryUsesFirstUse(t *testing.T) {
	rt := newRuntime(core.Env{})
	const model = "hy4-preview-f"

	if rt.trialExpired("cn", model, 14) {
		t.Fatal("从未使用过的试用模型不应被判过期")
	}

	rt.trial.mu.Lock()
	rt.trial.loadLocked("")
	rt.trial.state.FirstUse[trialKey("cn", model)] = time.Now().AddDate(0, 0, -15).UTC().Format(time.RFC3339)
	rt.trial.mu.Unlock()

	if !rt.trialExpired("cn", model, 14) {
		t.Fatal("首次使用超过 14 天应判过期")
	}
	if rt.trialExpired("global", model, 14) {
		t.Fatal("两个域的试用记录必须独立")
	}
}

// TestBlockedModelsPersistAcrossRestart 验证 11102 隔离落盘：重启后已确认
// 下线的试用模型不会重新出现在清单里。
func TestBlockedModelsPersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	rt := newRuntime(core.Env{})
	path := dir + "/" + trialStateFile
	key := blockedKey(Region("cn"), "hy4-preview-f")
	rt.trial.noteBlocked(path, key, time.Now())

	restarted := newRuntime(core.Env{})
	restarted.blockedLoaded = true
	restarted.blockedModels = restarted.trial.snapshotBlocked(path)
	if _, ok := restarted.blockedModels[key]; !ok {
		t.Fatal("隔离记录应从磁盘恢复")
	}

	models := []ModelInfo{{ID: "hy4-preview-f"}, {ID: "hy4flash"}}
	kept := restarted.filterBlockedModels(Region("cn"), models)
	if len(kept) != 1 || kept[0].ID != "hy4flash" {
		t.Fatalf("被隔离的模型应被摘掉，实际 %#v", kept)
	}
}
