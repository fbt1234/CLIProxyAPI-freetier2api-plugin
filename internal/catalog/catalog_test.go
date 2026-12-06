package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

type sampleModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// TestSaveLoadRoundTrip 验证快照能原样读回。
func TestSaveLoadRoundTrip(t *testing.T) {
	Configure(t.TempDir())
	models := []sampleModel{{ID: "GLM-5.4", Name: "GLM-5.4"}, {ID: "GLM-5.3"}}
	Save("demo", models)

	var got []sampleModel
	if !Load("demo", &got) {
		t.Fatal("Load 未命中刚写入的快照")
	}
	if len(got) != 2 || got[0].ID != "GLM-5.4" || got[1].ID != "GLM-5.3" {
		t.Fatalf("读回 = %+v", got)
	}
	if LoadedAt("demo").IsZero() {
		t.Fatal("LoadedAt 应返回落盘时刻")
	}
}

// TestLoadMissesWithoutSnapshot 验证冷启动不编造数据。
func TestLoadMissesWithoutSnapshot(t *testing.T) {
	Configure(t.TempDir())
	var got []sampleModel
	if Load("absent", &got) {
		t.Fatalf("不存在的快照不该命中: %+v", got)
	}
	if len(got) != 0 {
		t.Fatalf("未命中时不应写入 out: %+v", got)
	}
}

// TestLoadToleratesCorruption 验证坏文件按未命中处理，不 panic。
func TestLoadToleratesCorruption(t *testing.T) {
	dir := t.TempDir()
	Configure(dir)
	path := filepath.Join(dir, "models", "broken.json")
	if errMkdir := os.MkdirAll(filepath.Dir(path), 0o755); errMkdir != nil {
		t.Fatalf("mkdir: %v", errMkdir)
	}
	if errWrite := os.WriteFile(path, []byte("{not json"), 0o644); errWrite != nil {
		t.Fatalf("write: %v", errWrite)
	}
	var got []sampleModel
	if Load("broken", &got) {
		t.Fatal("损坏的快照不该命中")
	}
	if !LoadedAt("broken").IsZero() {
		t.Fatal("损坏快照的 LoadedAt 应为零值")
	}
}

// TestDisabledWhenUnconfigured 验证空目录时读写都是无操作。
func TestDisabledWhenUnconfigured(t *testing.T) {
	Configure("")
	Save("demo", []sampleModel{{ID: "x"}})
	var got []sampleModel
	if Load("demo", &got) {
		t.Fatal("未配置状态目录时不该命中")
	}
	if !LoadedAt("demo").IsZero() {
		t.Fatal("未配置状态目录时 LoadedAt 应为零值")
	}
}
