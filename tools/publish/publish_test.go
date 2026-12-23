package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fakeS3(t *testing.T) (*s3, map[string][]byte) {
	t.Helper()
	objects := map[string][]byte{}
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, isObject := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		data, ok := objects[key]
		switch {
		case !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=ak/"):
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPut && !isObject:
			created = true
		case r.Method == http.MethodPut:
			objects[key], _ = io.ReadAll(r.Body)
		case !created || isObject && !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(srv.Close)
	return newS3(map[string]string{"DEVX_S3_ENDPOINT": srv.URL, "DEVX_S3_ACCESS_KEY": "ak", "DEVX_S3_SECRET_KEY": "sk", "DEVX_S3_REGION": "us-east-1"}), objects
}

func TestPublishKeepsPlatformFields(t *testing.T) {
	store, objects := fakeS3(t)
	arts := []artifact{{arch: "linux-amd64", filename: "devx.zip", data: []byte("pkg")}}
	if err := publish(store, "1.9.0", "首个版本", arts, io.Discard); err != nil {
		t.Fatal(err)
	}
	// 平台随后标记了版本，并删除过另一个版本。
	var idx map[string]any
	if err := json.Unmarshal(objects[indexKey], &idx); err != nil {
		t.Fatal(err)
	}
	idx["versions"].([]any)[0].(map[string]any)["release_status"] = "release"
	idx["deleted_versions"] = []any{map[string]any{"version": "1.9.5"}}
	objects[indexKey], _ = json.Marshal(idx)

	if err := publish(store, "1.10.0", "", arts, io.Discard); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Versions []struct {
			Version string `json:"version"`
			Status  string `json:"release_status"`
			Note    string `json:"release_note"`
			Arches  map[string]map[string]struct {
				Key    string `json:"key"`
				Size   int    `json:"size"`
				SHA256 string `json:"sha256"`
			} `json:"arches"`
		} `json:"versions"`
		Deleted []any `json:"deleted_versions"`
	}
	if err := json.Unmarshal(objects[indexKey], &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Versions) != 2 || got.Versions[0].Version != "1.10.0" || len(got.Deleted) != 1 {
		t.Fatalf("版本顺序或删除记录不对：%+v", got)
	}
	if v := got.Versions[1]; v.Status != "release" || v.Note != "首个版本" {
		t.Errorf("平台维护的字段丢失：%+v", v)
	}
	pkg := got.Versions[0].Arches["linux-amd64"]["install"]
	if pkg.Key != "releases/1.10.0/linux-amd64/devx.zip" || pkg.Size != 3 || pkg.SHA256 != arts[0].sha256() || !bytes.Equal(objects[pkg.Key], arts[0].data) {
		t.Errorf("安装包记录不对：%+v", pkg)
	}

	for _, v := range []string{"1.9.0", "1.9.5"} {
		if err := publish(store, v, "", arts, io.Discard); err == nil {
			t.Errorf("版本 %s 不应能再次发布", v)
		}
	}
}

func TestSign(t *testing.T) {
	// 期望值由 botocore 的 S3SigV4Auth 对同一请求算出。
	store := newS3(map[string]string{"DEVX_S3_ACCESS_KEY": "ak", "DEVX_S3_SECRET_KEY": "sk", "DEVX_S3_REGION": "us-east-1"})
	req, err := http.NewRequest(http.MethodPut, "http://s3.example:8333/devx-artifacts/releases/index.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	store.sign(req, []byte("body"), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=876dbe636bb15bd91d0162d0872530e6ec3bb9a7bcec0414dc1f54303d930dd3") {
		t.Errorf("签名不符：%s", got)
	}
}
