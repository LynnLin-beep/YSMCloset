package perf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// 数据生成器：**只经 mariadb.Open + app.Tx 仓储写入**，不走 HTTP、不绕过业务逻辑。
//
// 这样做的代价是慢（每个模型十几次往返），但换来的是「基准数据与真实写入路径一致」：
// 词元索引、catalog_epoch、来源对账、发布指针都由业务代码建立。若改用批量 INSERT
// 造数，压测的就是一个现实中不存在的数据库形状。

// Generate 写入整套基准数据，返回落库摘要。
//
// 幂等性：调用方应先 Provision（删库重建）。本函数自身不做清理——「重跑」由
// 外部保证全新库，避免半成品数据被当成有效基线。
func Generate(ctx context.Context, db *mariadb.DB, dsn string, cfg Config, progress io.Writer) (*Meta, error) {
	cfg = cfg.WithDefaults()
	meta := &Meta{Config: cfg, PrimaryUser: "user-bench-viewer", GroupID: GroupTrusted}
	started := time.Now()

	if progress != nil {
		fmt.Fprintf(progress, "gen: seed 标签/组/策略/根目录\n")
	}
	if err := seedCatalog(ctx, db, meta, cfg); err != nil {
		return nil, err
	}

	// 分组时把事务边界对齐到组边界：否则跨分片的组会被两个事务并发 Ensure 同一个
	// 组键（INSERT ... ON DUPLICATE KEY 撞 insert-intention 锁 → 1213 死锁），
	// 而生产 ingest 是逐个来源串行处理，不会出现这种并发。对齐后每个组只归属一个事务。
	if cfg.GroupSize > 0 && cfg.ChunkSize%cfg.GroupSize != 0 {
		cfg.ChunkSize = (cfg.ChunkSize + cfg.GroupSize - 1) / cfg.GroupSize * cfg.GroupSize
	}

	chunks := (cfg.Models + cfg.ChunkSize - 1) / cfg.ChunkSize
	var (
		done     atomic.Int64
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	work := make(chan int)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := cfg.Workers
	if workers > chunks {
		workers = chunks
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range work {
				if ctx.Err() != nil {
					return
				}
				from := chunk * cfg.ChunkSize
				to := from + cfg.ChunkSize
				if to > cfg.Models {
					to = cfg.Models
				}
				if err := writeChunk(ctx, db, cfg, from, to); err != nil {
					// 不能用 atomic.Value 存错误：它要求每次存入同一个具体类型，
					// 两个分片同时失败（一个 *mysql.MySQLError、一个 fmt 包装错误）
					// 会直接 panic，把一个可诊断的写失败变成进程崩溃。
					setErr(err)
					cancel()
					return
				}
				n := done.Add(int64(to - from))
				if progress != nil && (chunk%10 == 0 || int(n) == cfg.Models) {
					elapsed := time.Since(started).Seconds()
					fmt.Fprintf(progress, "gen: %d/%d 模型 (%.0f 模型/秒)\n",
						n, cfg.Models, float64(n)/elapsed)
				}
			}
		}()
	}
	for c := 0; c < chunks; c++ {
		select {
		case work <- c:
		case <-ctx.Done():
			c = chunks
		}
	}
	close(work)
	wg.Wait()
	errMu.Lock()
	err := firstErr
	errMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("gen: 写入失败（库处于半成品状态，请重跑并重建库）: %w", err)
	}

	meta.GenerationMS = time.Since(started).Milliseconds()
	meta.Models = cfg.Models
	meta.Sources = cfg.Models

	// 落库后的精确规模：报告里的数据规模必须以 COUNT(*) 为准，
	// 不能用「配置里写了 50000」来充当证据。
	if n, err := Count(ctx, dsn, "model_tags"); err == nil {
		meta.ModelTags = int(n)
	}
	if n, err := Count(ctx, dsn, "model_terms"); err == nil {
		meta.ModelTerms = int(n)
	}
	if n, err := Count(ctx, dsn, "model_revisions"); err == nil {
		meta.Revisions = int(n)
	}
	if cfg.GroupSize > 0 {
		groups, err := Count(ctx, dsn, "model_groups")
		if err != nil {
			return nil, fmt.Errorf("gen: 统计 model_groups: %w", err)
		}
		grouped, err := CountQuery(ctx, dsn, "SELECT COUNT(*) FROM models WHERE group_id IS NOT NULL")
		if err != nil {
			return nil, fmt.Errorf("gen: 统计已分组模型: %w", err)
		}
		meta.Groups, meta.GroupedModels = int(groups), int(grouped)
		// 「有组库」的证据必须是库里的行数，而不是生成器的意图：组数或成员数不符
		// 就说明有模型没走上分组路径，后面的收敛数字测的会是另一个形状的库。
		if want := ExpectedGroupCount(cfg.Models, cfg.GroupSize); int(groups) != want {
			return nil, fmt.Errorf("gen: model_groups = %d 行，预期 %d 行（分组写入未按预期生效）",
				groups, want)
		}
		if int(grouped) != cfg.Models {
			return nil, fmt.Errorf("gen: 已分组模型 = %d，预期 %d（有模型没写 group_id）",
				grouped, cfg.Models)
		}
	}

	// 统计信息必须与刚灌进去的数据一致，否则测到的是「优化器缺统计」而不是算法成本
	// （见 AnalyzeTables 注释里的实测对比）。放在最后：ANALYZE 要在全部写入之后。
	if !cfg.NoAnalyze {
		if progress != nil {
			fmt.Fprintf(progress, "gen: ANALYZE TABLE（刷新优化器统计）\n")
		}
		tables := []string{"models", "sources", "model_tags", "model_terms", "model_revisions"}
		if cfg.GroupSize > 0 {
			tables = append(tables, "model_groups")
		}
		if err := AnalyzeTables(ctx, dsn, tables...); err != nil {
			return nil, err
		}
		meta.Analyzed = true
	}
	return meta, nil
}

// seedCatalog 写入标签、组、策略、根目录与一个浏览者账号。
func seedCatalog(ctx context.Context, db *mariadb.DB, meta *Meta, cfg Config) error {
	now := cfg.BaseTime
	return db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		for _, g := range []domain.GroupID{GroupTrusted, GroupOther} {
			if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: g, Name: string(g), CreatedAt: now}); err != nil {
				return err
			}
		}
		viewer := domain.User{
			ID: meta.PrimaryUser, Username: "bench-viewer",
			// 不是可用口令：基准账号只承载可见性判定，不参与认证。
			PasswordHash: "bench-not-a-real-hash", Role: domain.RoleViewer,
			Active: true, CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Identities().CreateUser(ctx, viewer); err != nil {
			return err
		}
		if err := tx.Identities().AddMember(ctx, GroupTrusted, meta.PrimaryUser); err != nil {
			return err
		}

		tags := BuildTags()
		for _, t := range tags {
			if err := tx.Tags().Create(ctx, domain.Tag{
				ID: t.ID, Type: t.Type, Name: t.Name, Canonical: t.Canonical,
			}); err != nil {
				return err
			}
			switch t.Type {
			case domain.TagAuthor:
				meta.Authors = append(meta.Authors, t.ID)
			case domain.TagWork:
				meta.Works = append(meta.Works, t.ID)
			case domain.TagCharacter:
				meta.Characters = append(meta.Characters, t.ID)
			case domain.TagRating:
				meta.Ratings = append(meta.Ratings, t.ID)
			case domain.TagCustom:
				meta.Customs = append(meta.Customs, t.ID)
			}
		}

		// 两个受限标签：adult 评级允许 GroupTrusted（被测主体可见），
		// nsfw 自定义标签只允许 GroupOther（被测主体不可见，用来验证过滤真的发生）。
		if err := tx.Policies().Set(ctx, RatingRestID, []domain.GroupID{GroupTrusted}, now); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, CustomHidden, []domain.GroupID{GroupOther}, now); err != nil {
			return err
		}
		meta.Restricted = []domain.TagID{RatingRestID, CustomHidden}

		return tx.Roots().Create(ctx, domain.Root{
			ID: RootID, Path: cfg.RootPath, Label: "bench", Enabled: true, CreatedAt: now,
		})
	})
}

// writeChunk 在一个事务内写入 [from,to) 区间的模型。
//
// 事务边界选择：单事务 200 模型，既能摊薄提交开销，又不会让失败重跑代价过大，
// 也不会长时间持有 catalog_epoch 行锁（各分片在 settings 上是串行的）。
func writeChunk(ctx context.Context, db *mariadb.DB, cfg Config, from, to int) error {
	// 并发写入下 InnoDB 会选择牺牲一个事务（1213 DEADLOCK）或锁等待超时（1205）。
	// 分片事务整体回滚，重试是安全且必要的：否则 50k 规模下必然有分片被打断。
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		if err = writeChunkOnce(ctx, db, cfg, from, to); err == nil {
			return nil
		}
		if !isRetryableLock(err) {
			return err
		}
		time.Sleep(time.Duration(20+rand.Intn(80)) * time.Millisecond * time.Duration(attempt+1))
	}
	return err
}

// writeChunkOnce 是一个分片的单次尝试（一个事务）。
func writeChunkOnce(ctx context.Context, db *mariadb.DB, cfg Config, from, to int) error {
	return db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		for i := from; i < to; i++ {
			shape := ShapeOf(cfg, i)
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID:       shape.SourceID,
				RootID:   RootID,
				RelPath:  GroupRelPath(cfg, i),
				FileKind: domain.FileDir,
				Status:   domain.SourceActive,
				// 来源代次与扫描代次来自同一轮对账，写 1 表示「本轮见过」。
				Generation: 1, ScanGeneration: 1,
				CreatedAt: shape.UpdatedAt.Add(-time.Hour), UpdatedAt: shape.UpdatedAt,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: shape.ID, SourceID: src.ID, DisplayName: shape.Name,
				SearchKey: textnorm.Normalize(shape.Name), State: domain.ModelPublished,
				CreatedAt: shape.UpdatedAt.Add(-time.Hour), UpdatedAt: shape.UpdatedAt,
			})
			if err != nil {
				return err
			}
			if !created {
				return fmt.Errorf("model %s 已存在（基准库不干净）", shape.ID)
			}
			// 标签经 PatchMetadata 写入：这是生产里唯一的普通标签写入路径，
			// 同时会重算词元并递增 catalog_epoch。
			if _, err := tx.Models().PatchMetadata(ctx, shape.ID, 1,
				domain.MetadataPatch{AddTags: shape.TagIDs()}, shape.UpdatedAt); err != nil {
				return err
			}
			if cfg.GroupSize > 0 {
				// 组归属只经 Models.AssignGroup 写入（与 ingest 的 syncGroup 同一个端口、
				// 同一条路径：它内部会 Ensure 建组并写 group_id/version_label/version_sort）。
				// 直接 INSERT model_groups 会绕过 group_key_hash 的唯一约束与 ID 派生，
				// 造出一个生产里不可能出现的库形状。
				assign, ok := GroupAssignmentOf(cfg, i)
				if !ok {
					return fmt.Errorf("gen: 模型 %s 的合成文件名未被版本解析器识别（group-size=%d）",
						shape.ID, cfg.GroupSize)
				}
				if err := tx.Models().AssignGroup(ctx, shape.ID,
					assign.Key, assign.Title, assign.Label, assign.Sort, shape.UpdatedAt); err != nil {
					return err
				}
			}
			if cfg.WithRevisions {
				rev := domain.ModelRevision{
					RevisionSummary: domain.RevisionSummary{
						ID:            domain.RevisionID("rev-" + string(shape.ID)),
						ModelID:       shape.ID,
						Generation:    1,
						FormatFamily:  "ysm",
						FormatVersion: "1.0",
						VersionBucket: "modern",
						Capability: domain.CapabilitySet{
							Indexed: domain.CapabilityOK,
							Static:  domain.CapabilityOK,
							Wheel:   domain.CapabilityOK,
						},
						CreatedAt: shape.UpdatedAt,
					},
					InputDigest:   "bench-digest",
					ProbeEvidence: "{}",
					IREDigest:     "bench-ir",
				}
				if err := tx.Revisions().Create(ctx, rev); err != nil {
					return err
				}
				if err := tx.Revisions().Publish(ctx, rev.ID, 1, shape.UpdatedAt); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// isRetryableLock 报告错误是否为可重试的锁冲突（死锁或锁等待超时）。
func isRetryableLock(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1213 || me.Number == 1205
	}
	return false
}
