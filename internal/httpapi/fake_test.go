package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// errNotImplemented 是 fake 未设置的方法返回值：显式暴露「测试没覆盖到」而不是静默成功。
var errNotImplemented = errors.New("fake: method not implemented")

// fakeService 实现完整的 app.Service，每个方法由一个可替换的函数字段承载。
// 未设置的函数返回 errNotImplemented，避免测试因默认放行而虚假通过。
type fakeService struct {
	principalFn           func(ctx context.Context, token string) (*domain.Principal, error)
	loginFn               func(ctx context.Context, username, password string) (*app.LoginResult, error)
	logoutFn              func(ctx context.Context, token string) error
	accountFn             func(ctx context.Context, p domain.Principal) (*app.Account, error)
	searchFn              func(ctx context.Context, p domain.Principal, req app.SearchRequest) (*app.SearchResult, error)
	suggestFn             func(ctx context.Context, p domain.Principal, prefix string, types []domain.TagType) ([]domain.TagSuggestion, error)
	detailFn              func(ctx context.Context, p domain.Principal, id domain.ModelID) (*domain.ModelDetail, error)
	patchModelFn          func(ctx context.Context, p domain.Principal, id domain.ModelID, expected int64, patch app.PatchRequest) (*domain.ModelDetail, error)
	bulkTagFn             func(ctx context.Context, p domain.Principal, req app.BulkTagRequest) (*app.BulkTagResult, error)
	previewFn             func(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*app.PreviewBundle, error)
	resourceFn            func(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, artifactID string, adminRoute bool) (*app.PreviewResource, error)
	reviewsFn             func(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.ReviewItem, string, error)
	decideFn              func(ctx context.Context, p domain.Principal, rev domain.RevisionID, expected int64, dec app.ReviewDecision) (*domain.ReviewItem, error)
	createRootFn          func(ctx context.Context, p domain.Principal, path, label string, trusted bool) (*domain.Root, error)
	setRootTrustedFn      func(ctx context.Context, p domain.Principal, rootID domain.RootID, trusted bool) error
	setRootDownloadFn     func(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error
	setRootFilenameTagsFn func(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error
	syncFilenamesFn       func(ctx context.Context, p domain.Principal, rootID domain.RootID, apply bool) (*domain.FilenameSyncReport, error)
	bindingsFn            func(ctx context.Context, p domain.Principal) ([]domain.PreviewBinding, error)
	createBindingFn       func(ctx context.Context, p domain.Principal, packageSourceID, plainSourceID domain.SourceID, packageVersion string) (*domain.PreviewBinding, error)
	revokeBindingFn       func(ctx context.Context, p domain.Principal, id string) error
	rootsFn               func(ctx context.Context, p domain.Principal) ([]domain.Root, error)
	requestScanFn         func(ctx context.Context, p domain.Principal, rootID domain.RootID) (*app.ScanAccepted, error)
	jobFn                 func(ctx context.Context, p domain.Principal, id domain.JobID) (*domain.JobView, error)
	jobEventsFn           func(ctx context.Context, p domain.Principal, id domain.JobID) (<-chan app.JobEvent, error)
	usersFn               func(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.User, string, error)
	createUserFn          func(ctx context.Context, p domain.Principal, req app.CreateUserRequest) (*domain.User, error)
	updateUserFn          func(ctx context.Context, p domain.Principal, id domain.UserID, req app.UpdateUserRequest) (*domain.User, error)
	groupsFn              func(ctx context.Context, p domain.Principal) ([]domain.Group, error)
	createGroupFn         func(ctx context.Context, p domain.Principal, name string) (*domain.Group, error)
	setMembersFn          func(ctx context.Context, p domain.Principal, id domain.GroupID, userIDs []domain.UserID) error
	groupMembersFn        func(ctx context.Context, p domain.Principal, id domain.GroupID) ([]domain.UserID, error)
	versionsFn            func(ctx context.Context, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error)
	openPackageFn         func(ctx context.Context, p domain.Principal, modelID domain.ModelID) (*domain.PackageStream, error)
	listModelGroupsFn     func(ctx context.Context, p domain.Principal) ([]domain.ModelGroup, error)
	mergeGroupFn          func(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error
	splitGroupFn          func(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error
	renameGroupFn         func(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, title string) error
	tagsFn                func(ctx context.Context, p domain.Principal, typ *domain.TagType, after string, limit int) ([]domain.Tag, error)
	createTagFn           func(ctx context.Context, p domain.Principal, typ domain.TagType, name string) (*domain.Tag, error)
	renameTagFn           func(ctx context.Context, p domain.Principal, id domain.TagID, name string) error
	mergeTagsFn           func(ctx context.Context, p domain.Principal, from, into domain.TagID) error
	policiesFn            func(ctx context.Context, p domain.Principal) ([]domain.TagPolicy, error)
	impactFn              func(ctx context.Context, p domain.Principal, tagID domain.TagID) (*app.PolicyImpact, error)
	setPolicyFn           func(ctx context.Context, p domain.Principal, tagID domain.TagID, groupIDs []domain.GroupID, expected *int64) error
	auditFn               func(ctx context.Context, p domain.Principal, f domain.AuditFilter) ([]domain.AuditEvent, string, error)

	// calls 记录最后一次被调用的名义键，用于断言「未授权时不应触达用例」。
	calls []string
}

func (f *fakeService) note(name string) { f.calls = append(f.calls, name) }

func (f *fakeService) called(name string) bool {
	for _, c := range f.calls {
		if c == name {
			return true
		}
	}
	return false
}

func (f *fakeService) Login(ctx context.Context, username, password string) (*app.LoginResult, error) {
	f.note("Login")
	if f.loginFn == nil {
		return nil, errNotImplemented
	}
	return f.loginFn(ctx, username, password)
}

func (f *fakeService) Logout(ctx context.Context, token string) error {
	f.note("Logout")
	if f.logoutFn == nil {
		return errNotImplemented
	}
	return f.logoutFn(ctx, token)
}

func (f *fakeService) Account(ctx context.Context, p domain.Principal) (*app.Account, error) {
	f.note("Account")
	if f.accountFn == nil {
		return nil, errNotImplemented
	}
	return f.accountFn(ctx, p)
}

func (f *fakeService) Principal(ctx context.Context, token string) (*domain.Principal, error) {
	f.note("Principal")
	if f.principalFn == nil {
		return nil, errNotImplemented
	}
	return f.principalFn(ctx, token)
}

func (f *fakeService) Search(ctx context.Context, p domain.Principal, req app.SearchRequest) (*app.SearchResult, error) {
	f.note("Search")
	if f.searchFn == nil {
		return nil, errNotImplemented
	}
	return f.searchFn(ctx, p, req)
}

func (f *fakeService) Suggest(ctx context.Context, p domain.Principal, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	f.note("Suggest")
	if f.suggestFn == nil {
		return nil, errNotImplemented
	}
	return f.suggestFn(ctx, p, prefix, types)
}

func (f *fakeService) ModelDetail(ctx context.Context, p domain.Principal, id domain.ModelID) (*domain.ModelDetail, error) {
	f.note("ModelDetail")
	if f.detailFn == nil {
		return nil, errNotImplemented
	}
	return f.detailFn(ctx, p, id)
}

func (f *fakeService) PatchModel(ctx context.Context, p domain.Principal, id domain.ModelID, expected int64, patch app.PatchRequest) (*domain.ModelDetail, error) {
	f.note("PatchModel")
	if f.patchModelFn == nil {
		return nil, errNotImplemented
	}
	return f.patchModelFn(ctx, p, id, expected, patch)
}

func (f *fakeService) BulkTag(ctx context.Context, p domain.Principal, req app.BulkTagRequest) (*app.BulkTagResult, error) {
	f.note("BulkTag")
	if f.bulkTagFn == nil {
		return nil, errNotImplemented
	}
	return f.bulkTagFn(ctx, p, req)
}

func (f *fakeService) Preview(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*app.PreviewBundle, error) {
	f.note("Preview")
	if f.previewFn == nil {
		return nil, errNotImplemented
	}
	return f.previewFn(ctx, p, id, rev, adminRoute)
}

func (f *fakeService) PreviewResource(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, artifactID string, adminRoute bool) (*app.PreviewResource, error) {
	f.note("PreviewResource")
	if f.resourceFn == nil {
		return nil, errNotImplemented
	}
	return f.resourceFn(ctx, p, id, rev, artifactID, adminRoute)
}

func (f *fakeService) Reviews(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.ReviewItem, string, error) {
	f.note("Reviews")
	if f.reviewsFn == nil {
		return nil, "", errNotImplemented
	}
	return f.reviewsFn(ctx, p, after, limit)
}

func (f *fakeService) DecideReview(ctx context.Context, p domain.Principal, rev domain.RevisionID, expected int64, dec app.ReviewDecision) (*domain.ReviewItem, error) {
	f.note("DecideReview")
	if f.decideFn == nil {
		return nil, errNotImplemented
	}
	return f.decideFn(ctx, p, rev, expected, dec)
}

func (f *fakeService) CreateRoot(ctx context.Context, p domain.Principal, path, label string, trusted bool) (*domain.Root, error) {
	f.note("CreateRoot")
	if f.createRootFn == nil {
		return nil, errNotImplemented
	}
	return f.createRootFn(ctx, p, path, label, trusted)
}

func (f *fakeService) Roots(ctx context.Context, p domain.Principal) ([]domain.Root, error) {
	f.note("Roots")
	if f.rootsFn == nil {
		return nil, errNotImplemented
	}
	return f.rootsFn(ctx, p)
}

func (f *fakeService) RequestScan(ctx context.Context, p domain.Principal, rootID domain.RootID) (*app.ScanAccepted, error) {
	f.note("RequestScan")
	if f.requestScanFn == nil {
		return nil, errNotImplemented
	}
	return f.requestScanFn(ctx, p, rootID)
}

func (f *fakeService) Job(ctx context.Context, p domain.Principal, id domain.JobID) (*domain.JobView, error) {
	f.note("Job")
	if f.jobFn == nil {
		return nil, errNotImplemented
	}
	return f.jobFn(ctx, p, id)
}

func (f *fakeService) JobEvents(ctx context.Context, p domain.Principal, id domain.JobID) (<-chan app.JobEvent, error) {
	f.note("JobEvents")
	if f.jobEventsFn == nil {
		return nil, errNotImplemented
	}
	return f.jobEventsFn(ctx, p, id)
}

func (f *fakeService) Users(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.User, string, error) {
	f.note("Users")
	if f.usersFn == nil {
		return nil, "", errNotImplemented
	}
	return f.usersFn(ctx, p, after, limit)
}

func (f *fakeService) CreateUser(ctx context.Context, p domain.Principal, req app.CreateUserRequest) (*domain.User, error) {
	f.note("CreateUser")
	if f.createUserFn == nil {
		return nil, errNotImplemented
	}
	return f.createUserFn(ctx, p, req)
}

func (f *fakeService) UpdateUser(ctx context.Context, p domain.Principal, id domain.UserID, req app.UpdateUserRequest) (*domain.User, error) {
	f.note("UpdateUser")
	if f.updateUserFn == nil {
		return nil, errNotImplemented
	}
	return f.updateUserFn(ctx, p, id, req)
}

func (f *fakeService) Groups(ctx context.Context, p domain.Principal) ([]domain.Group, error) {
	f.note("Groups")
	if f.groupsFn == nil {
		return nil, errNotImplemented
	}
	return f.groupsFn(ctx, p)
}

func (f *fakeService) CreateGroup(ctx context.Context, p domain.Principal, name string) (*domain.Group, error) {
	f.note("CreateGroup")
	if f.createGroupFn == nil {
		return nil, errNotImplemented
	}
	return f.createGroupFn(ctx, p, name)
}

func (f *fakeService) GroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID) ([]domain.UserID, error) {
	f.note("GroupMembers")
	if f.groupMembersFn == nil {
		return nil, errNotImplemented
	}
	return f.groupMembersFn(ctx, p, id)
}

func (f *fakeService) SetGroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID, userIDs []domain.UserID) error {
	f.note("SetGroupMembers")
	if f.setMembersFn == nil {
		return errNotImplemented
	}
	return f.setMembersFn(ctx, p, id, userIDs)
}

func (f *fakeService) Tags(ctx context.Context, p domain.Principal, typ *domain.TagType, after string, limit int) ([]domain.Tag, error) {
	f.note("Tags")
	if f.tagsFn == nil {
		return nil, errNotImplemented
	}
	return f.tagsFn(ctx, p, typ, after, limit)
}

func (f *fakeService) CreateTag(ctx context.Context, p domain.Principal, typ domain.TagType, name string) (*domain.Tag, error) {
	f.note("CreateTag")
	if f.createTagFn == nil {
		return nil, errNotImplemented
	}
	return f.createTagFn(ctx, p, typ, name)
}

func (f *fakeService) RenameTag(ctx context.Context, p domain.Principal, id domain.TagID, name string) error {
	f.note("RenameTag")
	if f.renameTagFn == nil {
		return errNotImplemented
	}
	return f.renameTagFn(ctx, p, id, name)
}

func (f *fakeService) MergeTags(ctx context.Context, p domain.Principal, from, into domain.TagID) error {
	f.note("MergeTags")
	if f.mergeTagsFn == nil {
		return errNotImplemented
	}
	return f.mergeTagsFn(ctx, p, from, into)
}

func (f *fakeService) Policies(ctx context.Context, p domain.Principal) ([]domain.TagPolicy, error) {
	f.note("Policies")
	if f.policiesFn == nil {
		return nil, errNotImplemented
	}
	return f.policiesFn(ctx, p)
}

func (f *fakeService) PolicyImpact(ctx context.Context, p domain.Principal, tagID domain.TagID) (*app.PolicyImpact, error) {
	f.note("PolicyImpact")
	if f.impactFn == nil {
		return nil, errNotImplemented
	}
	return f.impactFn(ctx, p, tagID)
}

func (f *fakeService) SetPolicy(ctx context.Context, p domain.Principal, tagID domain.TagID, groupIDs []domain.GroupID, expected *int64) error {
	f.note("SetPolicy")
	if f.setPolicyFn == nil {
		return errNotImplemented
	}
	return f.setPolicyFn(ctx, p, tagID, groupIDs, expected)
}

func (f *fakeService) Audit(ctx context.Context, p domain.Principal, filter domain.AuditFilter) ([]domain.AuditEvent, string, error) {
	f.note("Audit")
	if f.auditFn == nil {
		return nil, "", errNotImplemented
	}
	return f.auditFn(ctx, p, filter)
}

// ---- 测试辅助 ----------------------------------------------------------

// testAdmin 是测试里通用的管理员主体。
func testAdmin() domain.Principal {
	return domain.Principal{
		UserID:      "u-admin",
		Username:    "root",
		Role:        domain.RoleAdmin,
		Active:      true,
		Groups:      []domain.GroupID{"g-a"},
		PolicyEpoch: 3,
	}
}

// allowPrincipal 返回「任何令牌都映射到给定主体」的 fake 实现。
func allowPrincipal(p domain.Principal) func(context.Context, string) (*domain.Principal, error) {
	return func(context.Context, string) (*domain.Principal, error) {
		cp := p
		return &cp, nil
	}
}

// accountFor 构造 app.Account（类型字段未导出，只能逐字段赋值）。
func accountFor(p domain.Principal) *app.Account {
	a := &app.Account{PolicyEpoch: p.PolicyEpoch}
	a.User.ID = p.UserID
	a.User.Username = p.Username
	a.User.Role = p.Role
	a.User.Active = p.Active
	return a
}

type requestOpt func(*http.Request)

func sessionCookie(v string) requestOpt {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "ysmcloset_session", Value: v}) }
}

func csrfCookie(v string) requestOpt {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "ysmcloset_csrf", Value: v}) }
}

func header(k, v string) requestOpt {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func origin(v string) requestOpt {
	return func(r *http.Request) { r.Header.Set("Origin", v) }
}

func remoteAddr(v string) requestOpt {
	return func(r *http.Request) { r.RemoteAddr = v }
}

// authed 是「已登录 + CSRF 齐全 + 同源」的常规写请求选项。
func authed() []requestOpt {
	return []requestOpt{
		sessionCookie("session-token"),
		csrfCookie("csrf-token"),
		header("X-CSRF-Token", "csrf-token"),
		origin("http://example.com"),
	}
}

// serve 直接调用 Handler，返回 recorder。
func serve(h http.Handler, method, target, body string, opts ...requestOpt) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type errorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
	Details   []struct {
		Field  string `json:"field"`
		Reason string `json:"reason"`
	} `json:"details"`
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %v; raw=%q", err, rec.Body.String())
	}
	return body
}

func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("body is not JSON: %v; raw=%q", err, rec.Body.String())
	}
	return v
}

// SetRootTrusted 记录调用；默认未实现。
func (f *fakeService) SetRootTrusted(ctx context.Context, p domain.Principal, rootID domain.RootID, trusted bool) error {
	f.note("SetRootTrusted")
	if f.setRootTrustedFn == nil {
		return errNotImplemented
	}
	return f.setRootTrustedFn(ctx, p, rootID, trusted)
}

// Bindings 记录调用；默认未实现。
func (f *fakeService) Bindings(ctx context.Context, p domain.Principal) ([]domain.PreviewBinding, error) {
	f.note("Bindings")
	if f.bindingsFn == nil {
		return nil, errNotImplemented
	}
	return f.bindingsFn(ctx, p)
}

// CreateBinding 记录调用；默认未实现。
func (f *fakeService) CreateBinding(ctx context.Context, p domain.Principal, packageSourceID, plainSourceID domain.SourceID, packageVersion string) (*domain.PreviewBinding, error) {
	f.note("CreateBinding")
	if f.createBindingFn == nil {
		return nil, errNotImplemented
	}
	return f.createBindingFn(ctx, p, packageSourceID, plainSourceID, packageVersion)
}

// RevokeBinding 记录调用；默认未实现。
func (f *fakeService) RevokeBinding(ctx context.Context, p domain.Principal, id string) error {
	f.note("RevokeBinding")
	if f.revokeBindingFn == nil {
		return errNotImplemented
	}
	return f.revokeBindingFn(ctx, p, id)
}

// SetRootFilenameTags 记录调用；默认未实现。
func (f *fakeService) SetRootFilenameTags(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error {
	f.note("SetRootFilenameTags")
	if f.setRootFilenameTagsFn == nil {
		return errNotImplemented
	}
	return f.setRootFilenameTagsFn(ctx, p, rootID, enabled)
}

// SyncFilenames 记录调用；默认未实现。
func (f *fakeService) SyncFilenames(ctx context.Context, p domain.Principal, rootID domain.RootID, apply bool) (*domain.FilenameSyncReport, error) {
	f.note("SyncFilenames")
	if f.syncFilenamesFn == nil {
		return nil, errNotImplemented
	}
	return f.syncFilenamesFn(ctx, p, rootID, apply)
}

// SetRootDownloadEnabled 记录调用；默认未实现。
//
// 根级下载开关与下载端点本身分属两处（T7 管开关、T8 管下载），
// 因此这里单独一个函数字段，避免与 SetRootFilenameTags 的断言互相干扰。
func (f *fakeService) SetRootDownloadEnabled(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error {
	f.note("SetRootDownloadEnabled")
	if f.setRootDownloadFn == nil {
		return errNotImplemented
	}
	return f.setRootDownloadFn(ctx, p, rootID, enabled)
}

// Versions 记录调用；默认未实现。
func (f *fakeService) Versions(ctx context.Context, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	f.note("Versions")
	if f.versionsFn == nil {
		return nil, errNotImplemented
	}
	return f.versionsFn(ctx, p, modelID)
}

// OpenPackage 记录调用；默认未实现（未设置 fn 时下载处理器会得到 500，而不是 200 空流）。
func (f *fakeService) OpenPackage(ctx context.Context, p domain.Principal, modelID domain.ModelID) (*domain.PackageStream, error) {
	f.note("OpenPackage")
	if f.openPackageFn == nil {
		return nil, errNotImplemented
	}
	return f.openPackageFn(ctx, p, modelID)
}

// ListGroups 记录调用；默认未实现（注意：参数与返回值都是**模型组**，不是 ACL 用户组）。
func (f *fakeService) ListGroups(ctx context.Context, p domain.Principal) ([]domain.ModelGroup, error) {
	f.note("ListGroups")
	if f.listModelGroupsFn == nil {
		return nil, errNotImplemented
	}
	return f.listModelGroupsFn(ctx, p)
}

// MergeGroup 记录调用；默认未实现。
func (f *fakeService) MergeGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error {
	f.note("MergeGroup")
	if f.mergeGroupFn == nil {
		return errNotImplemented
	}
	return f.mergeGroupFn(ctx, p, groupID, modelIDs)
}

// SplitGroup 记录调用；默认未实现。
func (f *fakeService) SplitGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error {
	f.note("SplitGroup")
	if f.splitGroupFn == nil {
		return errNotImplemented
	}
	return f.splitGroupFn(ctx, p, groupID, modelIDs)
}

// RenameGroup 记录调用；默认未实现。
func (f *fakeService) RenameGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, title string) error {
	f.note("RenameGroup")
	if f.renameGroupFn == nil {
		return errNotImplemented
	}
	return f.renameGroupFn(ctx, p, groupID, title)
}
