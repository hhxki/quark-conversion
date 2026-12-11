package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type updateItem struct {
	entry
	Parent string
	Path   string
}

type pendingUpdate struct {
	Target string
	Before []string
	Item   entry
	Nodes  map[string]string
	Task   string
}

type updatePreview struct {
	Paths     []string `json:"paths"`
	Revision  string   `json:"revision"`
	RootItems bool     `json:"root_items"`
	Pending   bool     `json:"pending"`
}

var errUpdateConflict = errors.New("目标已有同名项目，已保留")

func (b *batch) sourceTree(ctx context.Context, remote remoteShare) ([]updateItem, error) {
	items := []updateItem{}
	seen := map[string]bool{}
	var walk func([]entry, string, string, int) error
	walk = func(entries []entry, parent, prefix string, depth int) error {
		names := map[string]bool{}
		for _, item := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := item.name()
			dir, known := item.directory()
			folded := strings.ToLower(name)
			if !known || item.ID == "" || item.ID == "0" || seen[item.ID] || name == "" || strings.Contains(name, "/") || names[folded] || depth >= 64 || len(items) >= 100000 {
				return errors.New("源目录结构无法可靠核对")
			}
			names[folded], seen[item.ID] = true, true
			path := prefix + name
			items = append(items, updateItem{entry: item, Parent: parent, Path: path})
			if dir {
				children, err := b.q.sourceEntries(ctx, remote, item.ID)
				if err != nil {
					return err
				}
				if err := walk(children, item.ID, path+"/", depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := walk(remote.Root, "0", "", 0)
	return items, err
}

func (r record) supportsUpdate() bool {
	return r.Phase == "complete" && r.SourceURL != "" && r.Target != "" && len(r.FIDs) > 0 && len(r.UpdateTree) > 0
}

type updateRecord struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

func (s *state) updateRecords(account string) ([]updateRecord, error) {
	rows, err := s.db.Query(`SELECT source,value FROM records WHERE account=?
		AND json_extract(value,'$.Phase')='complete' AND json_type(value,'$.UpdateTree')='object'
		ORDER BY rowid DESC`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []updateRecord{}
	for rows.Next() {
		var id, value string
		var rec record
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(value), &rec); err != nil {
			return nil, err
		}
		if rec.supportsUpdate() {
			items = append(items, updateRecord{ID: id, Title: rec.Title})
		}
	}
	return items, rows.Err()
}

func planUpdates(items []updateItem, baseline map[string]string) ([]updateItem, map[string]map[string]string, error) {
	var plan []updateItem
	groups := map[string]map[string]string{}
	selected := map[string]string{}
	for _, item := range items {
		group := selected[item.Parent]
		_, known := baseline[item.ID]
		if known {
			if group != "" {
				return nil, nil, fmt.Errorf("新目录包含已转存的项目，请手动核对：%s", item.Path)
			}
			continue
		}
		if group == "" {
			group = item.ID
			plan = append(plan, item)
			groups[group] = map[string]string{}
		}
		selected[item.ID] = group
		groups[group][item.ID] = item.Path
	}
	return plan, groups, nil
}

func (b *batch) updateTarget(ctx context.Context, rec record, item updateItem, current map[string]updateItem) (string, []entry, error) {
	target := rec.Target
	children, err := b.q.driveEntries(ctx, target)
	if err != nil {
		return "", nil, err
	}
	if !intersects(ids(children), rec.FIDs) {
		return "", nil, errors.New("原转存项目已移走或删除，无法确认目标目录")
	}
	var parents []updateItem
	for id := item.Parent; id != "0"; {
		parent := current[id]
		if parent.ID == "" || rec.UpdateTree[id] != parent.Path {
			return "", nil, errors.New("源目录结构已变更，无法确认目标目录")
		}
		parents = append(parents, parent)
		id = parent.Parent
	}
	for i := len(parents) - 1; i >= 0; i-- {
		name := parents[i].name()
		knownTarget := rec.UpdateDirs[parents[i].ID]
		target = ""
		for _, child := range children {
			dir, known := child.directory()
			if !known || !dir || child.name() != name {
				continue
			}
			if knownTarget != "" && child.ID != knownTarget {
				continue
			}
			if knownTarget == "" && i == len(parents)-1 && !intersects([]string{child.ID}, rec.FIDs) {
				continue
			}
			if target != "" {
				return "", nil, fmt.Errorf("目标目录存在重名：%s", name)
			}
			target = child.ID
		}
		if target == "" {
			return "", nil, fmt.Errorf("找不到原转存子目录：%s", parents[i].Path)
		}
		children, err = b.q.driveEntries(ctx, target)
		if err != nil {
			return "", nil, err
		}
	}
	for _, child := range children {
		if strings.EqualFold(child.name(), item.name()) {
			return "", nil, fmt.Errorf("%w：%s", errUpdateConflict, item.Path)
		}
	}
	return target, children, nil
}

func (b *batch) finishUpdate(ctx context.Context, id string, rec *record) error {
	p := rec.UpdatePending
	if p.Task == "" {
		return errors.New("上次补存未返回任务编号，请先手动核对目标目录")
	}
	task, err := b.q.task(ctx, p.Task)
	if err != nil {
		if errors.Is(err, errTaskFailed) {
			children, listErr := b.q.driveEntries(ctx, p.Target)
			if listErr == nil && (equalIDs(ids(children), p.Before) || len(children) == 0 && len(p.Before) == 0) {
				rec.UpdatePending = nil
				if saveErr := b.s.save(b.account, id, *rec); saveErr != nil {
					return saveErr
				}
				return errors.New("上次补存失败，目标目录没有新增项目，可以重新检查后再试")
			}
		}
		return writeProblem(err)
	}
	fids := task.Save.FIDs
	if len(fids) != 1 || fids[0] == "" || intersects(p.Before, fids) {
		children, err := b.q.driveEntries(ctx, p.Target)
		if err != nil {
			return err
		}
		fids, err = identifyNew(p.Before, children, []entry{p.Item})
		if err != nil {
			return err
		}
	}
	if dir, known := p.Item.directory(); known && dir {
		if rec.UpdateDirs == nil {
			rec.UpdateDirs = map[string]string{}
		}
		rec.UpdateDirs[p.Item.ID] = fids[0]
	}
	for node, path := range p.Nodes {
		rec.UpdateTree[node] = path
	}
	rec.UpdatePending = nil
	return b.s.save(b.account, id, *rec)
}

func (b *batch) updateShare(ctx context.Context, id, revision string, apply bool) (updatePreview, error) {
	preview := updatePreview{Paths: []string{}}
	rec, err := b.s.get(b.account, id)
	if err != nil {
		return preview, err
	}
	if !rec.supportsUpdate() {
		return preview, errors.New("这条记录缺少原链接或文件清单，已跳过")
	}
	if rec.UpdatePending != nil {
		if !apply {
			preview.Pending = true
			preview.Revision = "pending"
			return preview, nil
		}
		if revision != "pending" {
			return preview, errors.New("有待核对的补存任务，请重新检查")
		}
		err = b.finishUpdate(ctx, id, &rec)
		return preview, err
	}
	src := sources(rec.SourceURL)
	if len(src) != 1 || src[0].ID != id {
		return preview, errors.New("保存的原链接无效")
	}
	remote, err := b.q.inspect(ctx, src[0])
	if err != nil {
		return preview, err
	}
	current, err := b.sourceTree(ctx, remote)
	if err != nil {
		return preview, err
	}
	plan, groups, err := planUpdates(current, rec.UpdateTree)
	if err != nil {
		return preview, err
	}
	byID := make(map[string]updateItem, len(current))
	for _, item := range current {
		byID[item.ID] = item
	}
	for _, item := range plan {
		preview.Paths = append(preview.Paths, item.Path)
		preview.RootItems = preview.RootItems || item.Parent == "0"
	}
	// Hash the paths and source IDs included in each transfer, without transient access tokens.
	data, err := json.Marshal(struct {
		Target string
		FIDs   []string
		Nodes  map[string]map[string]string
	}{rec.Target, rec.FIDs, groups})
	if err != nil {
		return preview, err
	}
	preview.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	if !apply {
		return preview, nil
	}
	if revision != preview.Revision {
		return preview, errors.New("源分享已有变化，请重新检查")
	}
	var firstConflict error
	conflicts := 0
	for _, item := range plan {
		target, children, err := b.updateTarget(ctx, rec, item, byID)
		if errors.Is(err, errUpdateConflict) {
			if firstConflict == nil {
				firstConflict = err
			}
			conflicts++
			continue
		}
		if err != nil {
			return preview, err
		}
		expected := item.entry
		expected.Token = ""
		if item.Token == "" {
			return preview, errors.New("源项目缺少转存令牌")
		}
		rec.UpdatePending = &pendingUpdate{Target: target, Before: ids(children), Item: expected, Nodes: groups[item.ID]}
		if err := b.s.save(b.account, id, rec); err != nil {
			return preview, err
		}
		task, err := b.q.saveEntries(ctx, remote, item.Parent, target, []entry{item.entry})
		if err != nil {
			if definitelyRejected(err) {
				rec.UpdatePending = nil
				if saveErr := b.s.save(b.account, id, rec); saveErr != nil {
					return preview, saveErr
				}
			}
			return preview, writeProblem(err)
		}
		if task.ID == "" {
			return preview, errUncertain
		}
		rec.UpdatePending.Task = task.ID
		if err := b.s.save(b.account, id, rec); err != nil {
			return preview, err
		}
		if err := b.finishUpdate(ctx, id, &rec); err != nil {
			return preview, err
		}
	}
	if firstConflict != nil {
		return preview, fmt.Errorf("已补存 %d 项，跳过 %d 个同名项目。%w", len(plan)-conflicts, conflicts, firstConflict)
	}
	return preview, nil
}

func registerShareUpdates(mux *http.ServeMux, s *state) {
	mux.HandleFunc("POST /api/v1/updates/{operation}", func(w http.ResponseWriter, r *http.Request) {
		p, err := body[struct{ ID, Revision string }](w, r)
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		b, release, err := s.startBatch(r.Context(), "")
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		defer release()
		switch op := r.PathValue("operation"); op {
		case "list":
			items, err := s.updateRecords(b.account)
			if err != nil {
				respondError(w, http.StatusInternalServerError, err)
				return
			}
			respond(w, http.StatusOK, items)
		case "preview", "apply":
			preview, err := b.updateShare(r.Context(), p.ID, p.Revision, op == "apply")
			if err != nil {
				status := http.StatusBadGateway
				if accountPaused(err) {
					status = http.StatusTooManyRequests
				}
				respondError(w, status, err)
				return
			}
			respond(w, http.StatusOK, preview)
		default:
			http.NotFound(w, r)
		}
	})
}
