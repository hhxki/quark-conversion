package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestNativeShareUpdateResumesWithoutDuplicateTransfer(t *testing.T) {
	b, saves, _ := fixture(t)
	ctx := context.Background()
	src := sources("https://pan.quark.cn/s/original?pwd=A1b2")[0]
	if row := b.one(ctx, src, false); row.Status != created {
		t.Fatalf("initial conversion: %+v", row)
	}
	legacy := record{Phase: "complete", SourceURL: "https://pan.quark.cn/s/legacy", Target: "target", FIDs: []string{"stored"}}
	if err := b.s.save(b.account, "legacy", legacy); err != nil {
		t.Fatal(err)
	}
	items, err := b.s.updateRecords(b.account)
	if err != nil || len(items) != 1 || items[0].ID != src.ID {
		t.Fatalf("tracked records: %+v, %v", items, err)
	}
	rec, err := b.s.get(b.account, src.ID)
	if err != nil || rec.UpdateTree["nested-file"] != "Project/Readme.txt" || rec.UpdateDirs["source-dir"] != "stored" {
		t.Fatalf("missing baseline: %+v, %v", rec, err)
	}

	original := b.q.http.Transport
	addedSaves := 0
	failPoll := true
	conflict := true
	b.q.http.Transport = transport(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		path := strings.TrimPrefix(req.URL.Path, "/1/clouddrive")
		switch {
		case path == "/share/sharepage/detail" && query.Get("pdir_fid") == "source-dir":
			return remoteReply(200, nil, `{"code":0,"data":{"list":[{"fid":"nested-file","file_name":"Readme.txt","file":true,"size":17},{"fid":"new-file","file_name":"New.txt","file":true,"size":5,"share_fid_token":"new-token"}]}}`), nil
		case path == "/file/sort" && query.Get("pdir_fid") == "target":
			return remoteReply(200, nil, `{"code":0,"data":{"list":[{"fid":"stored","file_name":"Project","dir":true}]}}`), nil
		case path == "/file/sort" && query.Get("pdir_fid") == "stored":
			if conflict {
				return remoteReply(200, nil, `{"code":0,"data":{"list":[{"fid":"manual","file_name":"New.txt","file":true,"size":6}]}}`), nil
			}
			return remoteReply(200, nil, `{"code":0,"data":{"list":[{"fid":"manual","file_name":"Notes.txt","file":true,"size":6}]}}`), nil
		case path == "/share/sharepage/save":
			var payload struct {
				Parent string   `json:"pdir_fid"`
				Target string   `json:"to_pdir_fid"`
				FIDs   []string `json:"fid_list"`
				Tokens []string `json:"fid_token_list"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload.Parent != "source-dir" || payload.Target != "stored" ||
				!slices.Equal(payload.FIDs, []string{"new-file"}) || !slices.Equal(payload.Tokens, []string{"new-token"}) {
				t.Fatalf("unexpected delta payload: %+v", payload)
			}
			addedSaves++
			return remoteReply(200, nil, `{"code":0,"data":{"task_id":"update-task"}}`), nil
		case path == "/task" && query.Get("task_id") == "update-task":
			if failPoll {
				failPoll = false
				return nil, errors.New("connection interrupted")
			}
			return remoteReply(200, nil, `{"code":0,"data":{"status":2,"save_as":{"save_as_top_fids":["copied"]}}}`), nil
		default:
			return original.RoundTrip(req)
		}
	})

	preview, err := b.updateShare(ctx, src.ID, "", false)
	if err != nil || !slices.Equal(preview.Paths, []string{"Project/New.txt"}) || preview.RootItems {
		t.Fatalf("preview: %+v, %v", preview, err)
	}
	if _, err := b.updateShare(ctx, src.ID, "stale", true); err == nil {
		t.Fatal("stale preview accepted")
	}
	if _, err := b.updateShare(ctx, src.ID, preview.Revision, true); err == nil || addedSaves != 0 {
		t.Fatal("same-name destination was not protected")
	}
	conflict = false
	if _, err := b.updateShare(ctx, src.ID, preview.Revision, true); err == nil || addedSaves != 1 {
		t.Fatal("interrupted task should remain pending")
	}
	pending, err := b.updateShare(ctx, src.ID, "", false)
	if err != nil || !pending.Pending {
		t.Fatalf("pending preview: %+v, %v", pending, err)
	}
	if _, err := b.updateShare(ctx, src.ID, pending.Revision, true); err != nil || addedSaves != 1 {
		t.Fatalf("resume resubmitted transfer or failed: %d, %v", addedSaves, err)
	}
	next, err := b.updateShare(ctx, src.ID, "", false)
	if err != nil || next.Pending || len(next.Paths) != 0 || *saves != 1 {
		t.Fatalf("already transferred file was detected again: %+v, %v", next, err)
	}
}
