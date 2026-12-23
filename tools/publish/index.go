package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"golang.org/x/mod/semver"

	"github.com/Fracizz/dev-tools-cli/internal/update"
)

// index 是 releases/index.json。用通用 map 承载，平台写入的版本标记、说明和删除记录才能原样保留。
type index map[string]any

func readIndex(store *s3) (index, error) {
	data, err := store.get(indexKey)
	if err != nil {
		return nil, err
	}
	idx := index{}
	if data == nil {
		return idx, nil
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON：%w", indexKey, err)
	}
	return idx, nil
}

func (idx index) find(version string) map[string]any {
	list, _ := idx["versions"].([]any)
	for _, v := range list {
		if m, _ := v.(map[string]any); m != nil && m["version"] == version {
			return m
		}
	}
	return nil
}

func (idx index) checkPublishable(version string) error {
	if idx.find(version) != nil {
		return fmt.Errorf("版本 %s 已发布，请提升版本号", version)
	}
	deleted, _ := idx["deleted_versions"].([]any)
	for _, v := range deleted {
		if m, ok := v.(map[string]any); ok {
			v = m["version"]
		}
		if v == version {
			return fmt.Errorf("版本 %s 在平台上删除过，平台会继续隐藏它，请提升版本号", version)
		}
	}
	return nil
}

// add 加入新版本并按版本号降序排列，返回可写回的 JSON。
func (idx index) add(version, note string, arts []artifact, now time.Time) ([]byte, error) {
	ts := now.UTC().Format(time.RFC3339)
	arches := map[string]any{}
	for _, a := range arts {
		arches[a.arch] = map[string]any{update.PackageKind: map[string]any{
			"key": a.key(version), "filename": a.filename, "size": len(a.data),
			"sha256": a.sha256(), "published_at": ts,
		}}
	}
	entry := map[string]any{"version": version, "arches": arches}
	if note != "" {
		entry["release_note"] = note
	}
	list, _ := idx["versions"].([]any)
	list = append(list, entry)
	ver := func(i int) string {
		m, _ := list[i].(map[string]any)
		return "v" + fmt.Sprint(m["version"])
	}
	sort.SliceStable(list, func(i, j int) bool { return semver.Compare(ver(i), ver(j)) > 0 })
	idx["versions"] = list
	idx["bucket"] = bucket
	idx["updated_at"] = ts
	return json.MarshalIndent(idx, "", "  ")
}
