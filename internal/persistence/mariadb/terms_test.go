package mariadb

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func TestTermSetForText(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "ascii word: whole + unigrams + bigrams",
			in:   "miku",
			want: []string{"i", "ik", "k", "ku", "m", "mi", "miku", "u"},
		},
		{
			name: "two words do not produce cross-word grams",
			in:   "ab cd",
			want: []string{"a", "ab", "b", "c", "cd", "d"},
		},
		{
			name: "cjk word: whole word + unigrams + bigrams",
			in:   "小狐丸",
			want: []string{"丸", "小", "小狐", "小狐丸", "狐", "狐丸"},
		},
		{
			name: "punctuation is a separator",
			in:   "a-b",
			want: []string{"a", "b"},
		},
		{
			name: "empty",
			in:   "",
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := termSetForText(tc.in)
			sort.Strings(got)
			want := tc.want
			if len(got) == 0 && len(want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("termSetForText(%q) = %v, want %v", tc.in, got, want)
			}
		})
	}

	// 幂等性：同一文本两次得到同一集合（写入顺序稳定）。
	if a, b := termSetForText("ミク hatsune"), termSetForText("ミク hatsune"); !reflect.DeepEqual(a, b) {
		t.Fatalf("termSetForText is not deterministic: %v vs %v", a, b)
	}
}

func TestLiteralTerms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    string
		want  []string
		ok    bool
		empty bool
	}{
		{name: "single rune", in: "狐", want: []string{"狐"}, ok: true},
		{name: "two runes", in: "ミク", want: []string{"ミク"}, ok: true},
		{name: "three runes", in: "小狐丸", want: []string{"小狐", "狐丸"}, ok: true},
		{name: "blank is skipped", in: "  ", ok: true, empty: true},
		{name: "wildcard is unsatisfiable", in: "%", ok: false},
		{name: "quote is unsatisfiable", in: `"mik`, ok: false},
		{name: "star is unsatisfiable", in: "mik*", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := literalTerms(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if tc.empty {
				if len(got) != 0 {
					t.Fatalf("terms = %v, want none", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("literalTerms(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestReindexModelAndReindexAll 覆盖导出的重建索引入口（跨适配器等价性测试也要用它）。
func TestReindexModelAndReindexAll(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedModel(t, db, "model-1", "Miku Hatsune", domain.ModelPublished)

	// 人为清空词元，模拟「索引与目录脱节」。
	if _, err := db.sql.Exec(`DELETE FROM model_terms`); err != nil {
		t.Fatalf("clear terms: %v", err)
	}
	if got := termsOf(t, db, "model-1"); len(got) != 0 {
		t.Fatalf("terms = %v after clear, want none", got)
	}

	// ReindexModel 走事务内入口。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return ReindexModel(ctx, tx, "model-1")
	}); err != nil {
		t.Fatalf("ReindexModel: %v", err)
	}
	terms := termsOf(t, db, "model-1")
	if !terms["miku"] || !terms["hatsune"] || !terms["mi"] {
		t.Fatalf("terms after ReindexModel = %v", terms)
	}

	// ReindexModel 对不存在的模型返回 ErrNotFound。
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return ReindexModel(ctx, tx, "model-missing")
	})
	if err == nil {
		t.Fatal("ReindexModel of a missing model did not fail")
	}

	// ReindexAll 处理全部模型。
	seedModel(t, db, "model-2", "Kitsune", domain.ModelPublished)
	if _, err := db.sql.Exec(`DELETE FROM model_terms`); err != nil {
		t.Fatalf("clear terms: %v", err)
	}
	n, err := db.ReindexAll(ctx)
	if err != nil {
		t.Fatalf("ReindexAll: %v", err)
	}
	if n != 2 {
		t.Fatalf("ReindexAll reindexed %d models, want 2", n)
	}
	if !termsOf(t, db, "model-2")["kitsune"] {
		t.Fatalf("model-2 terms = %v", termsOf(t, db, "model-2"))
	}
}

// TestTagRenameRecomputesTermsInSameTransaction 验证标签改名/合并路径的接线：
// 词元只来自显示名（标签不进关键词索引），因此改名后词元集合必须**完全不变**，
// 且不能出现残留行或缺失行。
func TestTagRenameRecomputesTermsInSameTransaction(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{ID: "tag-x", Type: domain.TagCustom, Name: "X", Canonical: "x"}); err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{AddTags: []domain.TagID{"tag-x"}}, testNow); err != nil {
			return err
		}
		before, err := termsSnapshot(ctx, tx, "model-1")
		if err != nil {
			return err
		}
		// 标签改名：同一事务内必须重算（今天是 no-op，但接线必须在）。
		if err := tx.Tags().Rename(ctx, "tag-x", "胡桃", "胡桃"); err != nil {
			return err
		}
		after, err := termsSnapshot(ctx, tx, "model-1")
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("tag rename changed the terms: %v -> %v", before, after)
		}
		return nil
	}); err != nil {
		t.Fatalf("rename tag: %v", err)
	}

	// 合并路径同样重算，并保持词元与显示名一致。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{ID: "tag-y", Type: domain.TagCustom, Name: "Y", Canonical: "y"}); err != nil {
			return err
		}
		return tx.Tags().Merge(ctx, "tag-x", "tag-y")
	}); err != nil {
		t.Fatalf("merge tag: %v", err)
	}
	terms := termsOf(t, db, "model-1")
	if !terms["miku"] {
		t.Fatalf("terms after merge = %v, want the display-name terms", terms)
	}
	if len(terms) != len(termSetForText("miku")) {
		t.Fatalf("terms after merge = %v, want exactly the display-name term set", terms)
	}
}

// termsSnapshot 读取事务内某模型的词元（排序后便于比较）。
func termsSnapshot(ctx context.Context, tx app.Tx, id domain.ModelID) ([]string, error) {
	q, err := querierOf(tx)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT term FROM model_terms WHERE model_id = ? ORDER BY term ASC`, string(id))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, err
		}
		out = append(out, term)
	}
	return out, rows.Err()
}
