package main

// groups：手工整理"同一模型的多个版本"的组（ADR 0003 §5.1/§9）。
//
// 为什么需要 CLI：Web 端的中文路径要登录会话，而一次导入后往往要批量核对几十个组的
// 归属（哪些版本进了同一个组、哪个组的标题还没改）。CLI 让这些核对与修正可以在
// 运维窗口里脚本化。
//
// **本文件不重写任何规则**：merge/split/rename 直接调用 `app.MergeGroup/SplitGroup/
// RenameGroup`，校验顺序（403 → 422 → 404 → 409）、`group_locked` 的写入、审计事件
// 与目录代次递增都与 HTTP 端点（`/admin/model-groups*`）逐条相同。CLI 只做三件事：
// 解析参数、取主体、把结果说人话。
//
// 身份：用例层要求 `domain.Principal`。这里**不构造**临时管理员，而是从库里读出
// 真实账户（默认第一个启用中的 admin，可用 `--as <用户名>` 指定），理由有两条：
//   - 审计写的是 `actor_user_id`：构造一个库中不存在的 ID 会在审计里留下悬空主体，
//     "谁做的这次合并"就永久不可追溯；
//   - 受限资产的可读性按该账户的实际 ACL 判定（`policy.Evaluator.Resolve` 会用
//     `p.UserID` 重新读组成员）。管理员**不**因此获得受限资产读取权（设计稿 §2.1），
//     所以构造一个 Groups 为空的管理员会让"合并带受限标签的模型"莫名 404。
//
// 代价：库里必须先有管理员（`ysmcloset user-init`）。这与 HTTP 侧一致——没有账户就没有
// 任何可用的组操作入口——所以这里不做"没有管理员就现场造一个"的兜底。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
)

// groupsUsage 是 `ysmcloset groups` 的帮助文本（`ysmcloset groups` 不带子命令时打印）。
const groupsUsage = `用法: ysmcloset groups <list|merge|split|rename> [flags] [参数]

  list                        列出全部组：组 id / 标题 / 成员数 / 各成员版本号（降序）
      --json                  以 JSON 输出（脚本用）
  merge <groupId> <modelId>...  把模型并入组（写 group_locked，此后自动分组不再改归属）
  split <groupId> <modelId>...  把组内模型拆到一个新组（标题 = 原标题 + 「（拆分）」）
  rename <groupId> "新标题"      改组标题（成功后 manual=1，自动分组不再覆盖标题）

公共 flags（放在子命令前或位置参数之后都可以）：
  --db-dsn <dsn>     MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）
  --sqlite <path>    SQLite 备选后端（未设 --db-dsn 时生效）
  --data-dir <dir>   数据目录（预览缓存；默认取 YSMCLOSET_DATA_DIR 或 .data）
  --as <用户名>      以哪个管理员身份执行（默认：第一个启用中的 admin）
  --json             结构化输出；**只有 list 支持**（写操作只有一行结果，看退出码）

以 "-" 开头的标题或 modelId 用 -- 隔开，例如：
  ysmcloset groups rename mg-1 -- "-2.0 修复版"
`

// runGroups 是 `ysmcloset groups` 的入口：只做子命令分发。
func runGroups(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, groupsUsage)
		return errors.New("缺少子命令")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return runGroupsList(rest)
	case "merge":
		return runGroupsMerge(rest)
	case "split":
		return runGroupsSplit(rest)
	case "rename":
		return runGroupsRename(rest)
	case "-h", "--help", "help":
		fmt.Fprint(os.Stderr, groupsUsage)
		return nil
	default:
		fmt.Fprint(os.Stderr, groupsUsage)
		return fmt.Errorf("未知子命令 %q", sub)
	}
}

// groupsFlags 是四个子命令共用的存储与身份参数。
type groupsFlags struct {
	fs      *flag.FlagSet
	dbDSN   *string
	sqlite  *string
	dataDir *string
	as      *string
	// asJSON 注册在每个子命令上，但只有 list 认它：写操作（merge/split/rename）
	// 在解析后显式拒绝，好过让 flag 包抛出 "flag provided but not defined: -json"
	// 全家桶（那句话既没说清是哪个命令不支持，也没给出替代方案）。
	asJSON *bool
}

// newGroupsFlags 注册公共 flags（含 --json；写操作由调用方拒绝，见 errJSONUnsupported）。
func newGroupsFlags(name string) *groupsFlags {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	g := &groupsFlags{fs: fs}
	g.dbDSN = fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	g.sqlite = fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	g.dataDir = fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录（预览缓存）")
	g.as = fs.String("as", "", "以哪个管理员身份执行（默认第一个启用中的 admin）")
	g.asJSON = fs.Bool("json", false, "以 JSON 输出（仅 list 支持）")
	return g
}

// errJSONUnsupported 是写操作收到 --json 时的提示。
//
// 写操作只有一行结果（"已并入 …"），没有可结构化的载荷；而"有没有成功"由退出码表达，
// 这正是脚本需要的。所以这里不是"还没实现"，是"不该有"。
var errJSONUnsupported = errors.New(
	"merge/split/rename 不支持 --json（写操作只打印一行结果，成功与否看退出码）；" +
		"要结构化输出请用 ysmcloset groups list --json")

// runtime 用与其它子命令相同的姿势组装对象图（storageArgs → wire.Build）。
func (g *groupsFlags) runtime() (*wire.Runtime, error) {
	dsn, sqlitePath, err := storageArgs(*g.dbDSN, *g.sqlite)
	if err != nil {
		return nil, err
	}
	return wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *g.dataDir})
}

// parse 解析 flags 并返回位置参数。
//
// Go 的 flag 包在遇到第一个位置参数时就停止解析，而本组命令的位置参数是
// `<groupId> <modelId>...`——运维很自然会写成 `ysmcloset groups merge mg-1 mdl-a --db-dsn …`，
// 那样 `--db-dsn` 会被当成一个 modelId（然后报"模型不存在"），是最难查的一类误用。
// 所以这里先把 flags 与位置参数分开（`--` 之后的一律当位置参数），再交给 flag 包。
//
// 代价：以 `-` 开头的 modelId/标题必须用 `--` 隔开（如 `ysmcloset groups rename mg-1 -- "-2.0 修复"`）。
func (g *groupsFlags) parse(args []string) ([]string, error) {
	isBool := make(map[string]bool, 6)
	g.fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
			isBool[f.Name] = bf.IsBoolFlag()
		}
	})
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			// `--flag=value`：值已经在同一个 token 里，flag 包自己会处理。
			flags = append(flags, a)
			continue
		}
		flags = append(flags, a)
		if isBool[name] {
			continue
		}
		// 带值的 flag：把下一个 token 一起交给 flag 包（缺值时由它报错）。
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	if err := g.fs.Parse(flags); err != nil {
		return nil, err
	}
	return pos, nil
}

// ---- list ----

// groupMemberView / groupView 是 `--json` 的输出形状。
//
// 字段命名与 HTTP 的 `GET /admin/model-groups` 保持一致（id/groupKey/title/manual/
// memberCount），另加本命令独有的 `members[]`：HTTP 侧成员要单独取，CLI 一次给全。
type groupMemberView struct {
	ModelID      domain.ModelID `json:"modelId"`
	DisplayName  string         `json:"displayName"`
	VersionLabel string         `json:"versionLabel"`
	VersionSort  int64          `json:"versionSort"`
}

type groupView struct {
	ID          domain.ModelGroupID `json:"id"`
	GroupKey    string              `json:"groupKey"`
	Title       string              `json:"title"`
	Manual      bool                `json:"manual"`
	MemberCount int                 `json:"memberCount"`
	Members     []groupMemberView   `json:"members"`
}

func runGroupsList(args []string) error {
	g := newGroupsFlags("groups list")
	pos, err := g.parse(args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("list 不接受位置参数（收到 %q）", pos[0])
	}
	rt, err := g.runtime()
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	ctx := context.Background()
	p, err := resolveCLIPrincipal(ctx, rt.DB, *g.as)
	if err != nil {
		return err
	}
	groups, err := rt.App.ListGroups(ctx, p)
	if err != nil {
		return err
	}
	// 成员按组内版本降序：顺序来自 GroupRepo.Members 的 SQL
	// （两个适配器都是 `ORDER BY version_sort DESC, updated_at DESC, id ASC`），
	// CLI 不再二次排序——否则同一件事会有两份排序规则，改了适配器这里不会跟着改。
	members := make(map[domain.ModelGroupID][]domain.ModelSummary, len(groups))
	if err := rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		for _, grp := range groups {
			ms, err := tx.Groups().Members(ctx, grp.ID)
			if err != nil {
				return err
			}
			members[grp.ID] = ms
		}
		return nil
	}); err != nil {
		return err
	}
	// 稳定输出：按标题、再按组 id。组 id 是随机段，只靠它排序读起来是乱序的。
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Title != groups[j].Title {
			return groups[i].Title < groups[j].Title
		}
		return groups[i].ID < groups[j].ID
	})

	views := make([]groupView, 0, len(groups))
	for _, grp := range groups {
		v := groupView{
			ID: grp.ID, GroupKey: grp.GroupKey, Title: grp.Title,
			Manual: grp.Manual, MemberCount: grp.MemberCount,
			Members: make([]groupMemberView, 0, len(members[grp.ID])),
		}
		for _, m := range members[grp.ID] {
			v.Members = append(v.Members, groupMemberView{
				ModelID: m.ID, DisplayName: m.DisplayName,
				VersionLabel: m.VersionLabel, VersionSort: m.VersionSort,
			})
		}
		views = append(views, v)
	}

	if *g.asJSON {
		out, err := json.MarshalIndent(views, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil
	}
	if len(views) == 0 {
		fmt.Println("没有任何模型组（尚未扫描入库，或所有模型都没有版本组归属）")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "组 id\t标题\t成员数\t版本（降序）")
	total := 0
	for _, v := range views {
		total += len(v.Members)
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", v.ID, groupTitle(v), v.MemberCount, memberVersions(v.Members))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("\n共 %d 个组，成员合计 %d 条（每行一次模型版本；标题带「（人工）」表示 manual=1，"+
		"改名后自动分组不再覆盖它）\n", len(views), total)
	return nil
}

// groupTitle 渲染标题，并标出 manual=1 的组。
//
// 为什么要在 CLI 里露出 manual：它是"自动分组不再改这个组的标题"的唯一可见信号
// （ADR 0003 §3.1）。运维排查"为什么扫描后标题没跟着变"时，第一个要看的就是它。
func groupTitle(v groupView) string {
	if v.Manual {
		return v.Title + "（人工）"
	}
	return v.Title
}

// memberVersions 把成员渲染成 `2.0 [mdl-x] · 1.0 [mdl-y]`。
//
// 版本号为空表示"该版本没有版本词元"（ADR 0003 §2.2），显式写成「未标版本」而不是
// 空串——空串会让人以为是输出截断了。模型 id 一起给出来，因为 merge/split 需要它。
func memberVersions(members []groupMemberView) string {
	if len(members) == 0 {
		return "—（空组）"
	}
	out := ""
	for i, m := range members {
		if i > 0 {
			out += " · "
		}
		label := m.VersionLabel
		if label == "" {
			label = "未标版本"
		}
		out += fmt.Sprintf("%s [%s]", label, m.ModelID)
	}
	return out
}

// ---- merge / split / rename ----

func runGroupsMerge(args []string) error {
	return runGroupMutation("groups merge", args, func(rt *wire.Runtime, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) (string, error) {
		if err := rt.App.MergeGroup(context.Background(), p, groupID, modelIDs); err != nil {
			return "", err
		}
		return fmt.Sprintf("已并入 %s：%d 个模型（归属已锁定，自动分组不再改动）", groupID, len(modelIDs)), nil
	})
}

func runGroupsSplit(args []string) error {
	return runGroupMutation("groups split", args, func(rt *wire.Runtime, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) (string, error) {
		if err := rt.App.SplitGroup(context.Background(), p, groupID, modelIDs); err != nil {
			return "", err
		}
		// 用例只返回 error（新组 id 在事务内产生，不外泄）；让运维用 list 复核，
		// 而不是让 CLI 猜一个新组 id。
		return fmt.Sprintf("已从 %s 拆出 %d 个模型到新组（标题为原标题 + 「（拆分）」；用 ysmcloset groups list 查新组 id）",
			groupID, len(modelIDs)), nil
	})
}

// runGroupsRename 单独实现（不复用 runGroupMutation）：它的第二个位置参数是**标题**
// 而不是模型 id。标题里可以有空格，因此只接受"用引号包起来的一个参数"；多给的参数
// 一律当作误用报错，而不是把后半个标题悄悄丢掉。
func runGroupsRename(args []string) error {
	g := newGroupsFlags("groups rename")
	pos, err := g.parse(args)
	if err != nil {
		return err
	}
	if *g.asJSON {
		return errJSONUnsupported
	}
	if len(pos) != 2 {
		return errors.New(`用法: ysmcloset groups rename <groupId> "新标题"（标题含空格必须加引号）`)
	}
	groupID := domain.ModelGroupID(pos[0])
	title := pos[1]
	if groupID == "" {
		return errors.New("groupId 不能为空")
	}

	rt, err := g.runtime()
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	ctx := context.Background()
	p, err := resolveCLIPrincipal(ctx, rt.DB, *g.as)
	if err != nil {
		return err
	}
	// 标题的裁剪与长度校验在用例层（RenameGroup 在任何判定前 TrimSpace），CLI 不重复。
	if err := rt.App.RenameGroup(ctx, p, groupID, title); err != nil {
		return groupOpErr(err)
	}
	fmt.Printf("已改组 %s 的标题为 %q（manual=1，自动分组不再覆盖）\n", groupID, title)
	return nil
}

// runGroupMutation 是 merge/split 的公共骨架：解析 <groupId> + <modelId>...，
// 取主体，调用例，打印结果。op 的返回值是成功时要打印的一行。
//
// rename 不复用它：那里的第二个位置参数是标题而不是模型 id（见 runGroupsRename）。
func runGroupMutation(name string, args []string, op func(*wire.Runtime, domain.Principal, domain.ModelGroupID, []domain.ModelID) (string, error)) error {
	g := newGroupsFlags(name)
	pos, err := g.parse(args)
	if err != nil {
		return err
	}
	if *g.asJSON {
		return errJSONUnsupported
	}
	if len(pos) < 2 {
		return fmt.Errorf("用法: ysmcloset %s <groupId> <modelId>...", name)
	}
	groupID := domain.ModelGroupID(pos[0])
	if groupID == "" {
		return errors.New("groupId 不能为空")
	}
	rest := make([]domain.ModelID, 0, len(pos)-1)
	for _, a := range pos[1:] {
		if a == "" {
			return errors.New("modelId 不能为空")
		}
		rest = append(rest, domain.ModelID(a))
	}

	rt, err := g.runtime()
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	ctx := context.Background()
	p, err := resolveCLIPrincipal(ctx, rt.DB, *g.as)
	if err != nil {
		return err
	}
	msg, err := op(rt, p, groupID, rest)
	if err != nil {
		return groupOpErr(err)
	}
	fmt.Println(msg)
	return nil
}

// groupOpErr 把用例层的哨兵错误翻成运维能据以行动的提示。
//
// 只加提示、不改语义：HTTP 侧的 403/404/409/422 映射在 httpapi.classify 里，
// 这里不复制那套映射，也不吞掉原始错误（%w 保留链）。
func groupOpErr(err error) error {
	switch {
	case errors.Is(err, domain.ErrDuplicateVersion):
		return fmt.Errorf("并入后同一组会出现重复版本号（先改版本号再并）: %w", err)
	case errors.Is(err, domain.ErrNotFound):
		return fmt.Errorf("组或模型不存在，或对当前管理员不可见: %w", err)
	case errors.Is(err, domain.ErrForbidden):
		// CLI 只会以 admin 主体调用（findAdminUser 拒绝非 admin 账户），所以走到这里
		// 说明该账户在执行期间不再是编辑者/管理员（被降级或禁用）。别写"需要 admin 或
		// editor"——那会让人以为 CLI 也可以用 editor，而 CLI 从不会这么做。
		return fmt.Errorf("该管理员账户当前没有编辑权限（执行期间被降级/禁用？）；用 --as 指定一个启用中的 admin: %w", err)
	case errors.Is(err, domain.ErrConflict):
		return fmt.Errorf("资源状态不允许该操作（split 的模型不在该组？）: %w", err)
	case errors.Is(err, domain.ErrUnauthorized):
		return fmt.Errorf("账户凭证无效（用 --as 指定一个启用中的 admin）: %w", err)
	}
	return err
}

// ---- 主体解析 ----

// resolveCLIPrincipal 读出执行组操作的主体。
//
// as 为空时取"第一个启用中的管理员"：账户 ID 与用户名都来自 users 表，因此
// 审计里的 actor_user_id 可追溯，受限资产的可见性也按该账户的真实组成员判定。
//
// 为什么不像 HTTP 那样从会话取：CLI 没有会话，而用例层的入参就是 Principal。
// 这里做的是"服务端等价物"——同样的 users 行、同样的组成员、同样的策略代次。
func resolveCLIPrincipal(ctx context.Context, db app.Store, as string) (domain.Principal, error) {
	var p domain.Principal
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		u, err := findAdminUser(ctx, tx, as)
		if err != nil {
			return err
		}
		groups, err := tx.Identities().GroupsOfUser(ctx, u.ID)
		if err != nil {
			return err
		}
		policyEpoch, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		p = domain.Principal{
			UserID:      u.ID,
			Username:    u.Username,
			Role:        u.Role,
			Active:      u.Active,
			Groups:      groups,
			PolicyEpoch: policyEpoch,
		}
		return nil
	})
	return p, err
}

// cliUserPageSize 是翻页找管理员时的页大小（账户数在运维库里很小，一页足够，
// 但仍是循环而不是"只查第一页"，否则管理员排在后面时会误报"没有管理员"）。
const cliUserPageSize = 200

// findAdminUser 按用户名精确找，或返回第一个启用中的管理员。
func findAdminUser(ctx context.Context, tx app.Tx, as string) (*domain.User, error) {
	if as != "" {
		u, err := tx.Identities().UserByUsername(ctx, as)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, fmt.Errorf("找不到账户 %q", as)
			}
			return nil, err
		}
		if u.Role != domain.RoleAdmin {
			return nil, fmt.Errorf("账户 %q 的角色是 %s，组操作需要 admin", as, u.Role)
		}
		if !u.Active {
			return nil, fmt.Errorf("账户 %q 已禁用", as)
		}
		return u, nil
	}
	var after domain.UserID
	for {
		users, err := tx.Identities().ListUsers(ctx, after, cliUserPageSize)
		if err != nil {
			return nil, err
		}
		if len(users) == 0 {
			return nil, errors.New("库里没有可用的管理员：先执行 ysmcloset user-init，或用 --as 指定账户")
		}
		for i := range users {
			if users[i].Role == domain.RoleAdmin && users[i].Active {
				return &users[i], nil
			}
		}
		after = users[len(users)-1].ID
		if len(users) < cliUserPageSize {
			return nil, errors.New("库里没有启用中的管理员：先执行 ysmcloset user-init，或用 --as 指定账户")
		}
	}
}
