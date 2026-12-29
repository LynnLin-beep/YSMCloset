package app

import (
	"context"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// recordingSyncer 记录"改名那一刻的 ctx 是否还活着"。
type recordingSyncer struct {
	called   bool
	ctxAlive bool
	err      error
}

// SyncRoot 在本用例里不该被调用（只测标签变更后的单模型改名）。
func (r *recordingSyncer) SyncRoot(context.Context, domain.RootID, bool) (domain.FilenameSyncReport, error) {
	return domain.FilenameSyncReport{}, nil
}

func (r *recordingSyncer) SyncModel(ctx context.Context, _ domain.ModelID) (domain.FilenameSyncEntry, error) {
	r.called = true
	r.ctxAlive = ctx.Err() == nil
	return domain.FilenameSyncEntry{Reason: domain.FilenameSyncUnchanged}, r.err
}

// TestSyncModelFilenameIgnoresRequestCancellation 钉住"派生改名不继承请求上下文"。
//
// 场景：PATCH 标签已经把变更提交了，客户端随后断开（服务端 ctx 取消）。此时若改名沿用
// 那个 ctx，SyncModel 会带着已取消的上下文进事务，直接失败——库里标签改了、文件名没改，
// 用户界面看着一致，直到下一次整根同步才莫名其妙地"自己修好"。
//
// 派生动作必须有**自己的**期限（5 s），而不是继承一个可能瞬间消失的请求。
func TestSyncModelFilenameIgnoresRequestCancellation(t *testing.T) {
	ta := newTestApp(t)
	syncer := &recordingSyncer{}
	ta.App.filenameSync = syncer

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟"客户端已经断开"

	ta.App.syncModelFilename(ctx, "mdl-whatever")

	if !syncer.called {
		t.Fatal("改名没有被调用：派生动作被请求取消跳过了")
	}
	if !syncer.ctxAlive {
		t.Fatal("改名拿到的 ctx 已取消：应当用 context.WithoutCancel 脱离请求")
	}
}

// TestSyncModelFilenameLogsAndSwallows 确认改名失败不影响已经提交的标签变更（只记日志）。
func TestSyncModelFilenameLogsAndSwallows(t *testing.T) {
	ta := newTestApp(t)
	ta.App.filenameSync = &recordingSyncer{err: context.DeadlineExceeded}

	// 不 panic、不返回错误（调用方在事务提交之后调用它，没有可回滚的对象）。
	ta.App.syncModelFilename(context.Background(), "mdl-whatever")
}
