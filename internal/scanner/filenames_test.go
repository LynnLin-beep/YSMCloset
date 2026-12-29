package scanner

// 文件名同步里"新建了哪些标签"的计数口径（filenames.go 的 attachFilenameTags）。
//
// 为什么不走 SyncFilenames 的整根流程：这里要钉的只是"回调被 WithTx 重跑后，
// 新建标签列表会不会翻倍"，而整根同步需要 roots/sources/models/tags 四套仓储 +
// 真实文件系统；直接调 attachFilenameTags 用一个最小假库就能把这条语义钉住，
// 整根流程本身由 tests/acceptance 的 m4 用例覆盖。

import (
	"context"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// attachStore 是 attachFilenameTags 用例的最小假库：只有一张 tags 表 + 一个模型。
//
// 事务语义按"回调返回错误即整体回滚"实现（快照/恢复），因为本用例要模拟
// MariaDB 版 WithTx 的整段重跑：只有回滚得像真的，重跑才落在同一份空白数据上。
type attachStore struct {
	tags  map[string]domain.Tag // canonical → tag
	calls int                   // 写入型回调被调用次数（含重跑）
}

func newAttachStore() *attachStore { return &attachStore{tags: map[string]domain.Tag{}} }

func (s *attachStore) Close() error { return nil }

func (s *attachStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	for attempt := 1; ; attempt++ {
		snapshot := make(map[string]domain.Tag, len(s.tags))
		for k, v := range s.tags {
			snapshot[k] = v
		}
		wrote := false
		err := fn(ctx, attachTx{store: s, wrote: &wrote})
		if wrote {
			s.calls++
		}
		if err != nil {
			s.tags = snapshot // fn 返回错误 → 事务回滚
			return err
		}
		if attempt == 1 && wrote {
			// 模拟 1213：本次事务作废，整段重跑回调一次（42d3e12 的 WithTx 语义）。
			s.tags = snapshot
			continue
		}
		return nil
	}
}

type attachTx struct {
	app.Tx
	store *attachStore
	wrote *bool
}

func (t attachTx) Tags() app.TagRepo     { return &attachTags{store: t.store, wrote: t.wrote} }
func (t attachTx) Models() app.ModelRepo { return &attachModels{wrote: t.wrote} }

type attachTags struct {
	app.TagRepo
	store *attachStore
	wrote *bool
}

func (r *attachTags) ByCanonical(ctx context.Context, typ domain.TagType, canonical string) (*domain.Tag, error) {
	tag, ok := r.store.tags[canonical]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &tag, nil
}

func (r *attachTags) Create(ctx context.Context, tag domain.Tag) error {
	*r.wrote = true
	r.store.tags[tag.Canonical] = tag
	return nil
}

type attachModels struct {
	app.ModelRepo
	wrote *bool
}

func (m *attachModels) Get(ctx context.Context, id domain.ModelID) (*domain.Model, error) {
	return &domain.Model{ID: id, RowVersion: 1}, nil
}

func (m *attachModels) PatchMetadata(ctx context.Context, id domain.ModelID, expectedRowVersion int64, patch domain.MetadataPatch, now time.Time) (int64, error) {
	*m.wrote = true
	return expectedRowVersion + 1, nil
}

// TestAttachFilenameTagsCreatedNotDoubledByTransactionRetry 钉住"重跑不翻倍"。
//
// 首次写事务已经建好 "cc" 标签后被注入失败并整体回滚，WithTx 重跑整段回调；
// created 若直接 append 到命名返回值，重试就会把同一个标签记两遍——前端/日志
// 会看到"新建了 cc、cc"，而库里只有一个标签。
func TestAttachFilenameTagsCreatedNotDoubledByTransactionRetry(t *testing.T) {
	store := newAttachStore()
	sc := New(Deps{Store: store})

	created, attached, err := sc.attachFilenameTags(context.Background(), "mdl-1", []string{"cc"}, nil, FileNameSyncPolicy(), true, "")
	if err != nil {
		t.Fatalf("attachFilenameTags: %v", err)
	}
	if store.calls != 2 {
		t.Fatalf("写入型回调被调用 %d 次，want 2（用例没触发重跑，下面的断言就没有意义）", store.calls)
	}
	if len(created) != 1 || created[0] != "cc" {
		t.Fatalf("created = %v, want 恰好 [cc]（重跑不得把同一批新建标签记两遍）", created)
	}
	if len(attached) != 1 || attached[0] != "cc" {
		t.Fatalf("attached = %v, want [cc]", attached)
	}
	// 与假库的事实保持一致：回滚后重跑只留下一个标签。
	if len(store.tags) != 1 {
		t.Fatalf("tags 表有 %d 个标签，want 1（首次尝试必须已整体回滚）", len(store.tags))
	}
}
