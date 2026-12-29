// Package mcpserver 提供 YSMCloset 的标准 Model Context Protocol (MCP) JSON-RPC 2.0 服务端。
//
// 安全边界：
//   - 所有读写均委托给 app.Service 并携带显式绑定的真实 domain.Principal，不绕过 ACL 与审计；
//   - 严禁经 MCP 创建或修改受控 rating（年龄分级）标签；
//   - 默认 stdio 传输：协议消息走 stdout，日志只走 stderr。
package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const protocolVersion = "2024-11-05"

// Server 是面向单个已授权主体的 MCP 服务端。
type Server struct {
	App        app.Service
	Classifier *classifier.Service
	Principal  domain.Principal
	Version    string
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ServeStdio 从 r 逐行读取 JSON-RPC 2.0 请求并将响应写入 w，直到 EOF 或 ctx 取消。
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}
		resp := s.handle(ctx, req)
		if resp == nil {
			// JSON-RPC notification（无 id）不回写响应。
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handle(ctx context.Context, req rpcRequest) *rpcResponse {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "initialize":
		ver := s.Version
		if ver == "" {
			ver = "dev"
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]string{
					"name":    "ysmcloset-mcp",
					"version": ver,
				},
			},
		}
	case "notifications/initialized":
		return nil
	case "ping":
		if isNotification {
			return nil
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
		}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		res := s.callTool(ctx, params.Name, params.Arguments)
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
	default:
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) toolResult {
	if s.App == nil {
		return errorToolResult(errors.New("mcp server not initialized"))
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	var (
		out any
		err error
	)
	switch name {
	case "search_models":
		out, err = s.toolSearchModels(ctx, rawArgs)
	case "get_model_detail":
		out, err = s.toolGetModelDetail(ctx, rawArgs)
	case "list_tags":
		out, err = s.toolListTags(ctx, rawArgs)
	case "create_tag":
		out, err = s.toolCreateTag(ctx, rawArgs)
	case "apply_model_tags":
		out, err = s.toolApplyModelTags(ctx, rawArgs)
	case "bulk_tag_models":
		out, err = s.toolBulkTagModels(ctx, rawArgs)
	case "classify_model":
		out, err = s.toolClassifyModel(ctx, rawArgs)
	default:
		return errorToolResult(fmt.Errorf("unknown tool: %s", name))
	}
	if err != nil {
		return errorToolResult(err)
	}
	payload, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return errorToolResult(err)
	}
	return toolResult{
		Content: []toolContent{{Type: "text", Text: string(payload)}},
	}
}

func errorToolResult(err error) toolResult {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

func (s *Server) toolSearchModels(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Query        string `json:"query"`
		UntaggedOnly bool   `json:"untaggedOnly"`
		Limit        int    `json:"limit"`
		Cursor       string `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.Limit <= 0 || args.Limit > 100 {
		args.Limit = 20
	}
	res, err := s.App.Search(ctx, s.Principal, app.SearchRequest{
		Query:  args.Query,
		Cursor: args.Cursor,
		Limit:  args.Limit,
	})
	if err != nil {
		return nil, err
	}
	items := res.Items
	if args.UntaggedOnly {
		filtered := make([]domain.ModelSummary, 0, len(items))
		for _, m := range items {
			if !hasClassifiableTag(m.Tags) {
				filtered = append(filtered, m)
			}
		}
		items = filtered
	}
	return map[string]any{
		"items":         items,
		"nextCursor":    res.NextCursor,
		"totalEstimate": res.TotalEstimate,
	}, nil
}

func (s *Server) toolGetModelDetail(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ModelID domain.ModelID `json:"modelId"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.ModelID == "" {
		return nil, errors.New("modelId is required")
	}
	return s.App.ModelDetail(ctx, s.Principal, args.ModelID)
}

func (s *Server) toolListTags(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Type   string `json:"type"`
		Prefix string `json:"prefix"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.Limit <= 0 || args.Limit > 200 {
		args.Limit = 100
	}
	var typPtr *domain.TagType
	if strings.TrimSpace(args.Type) != "" {
		t := domain.TagType(strings.TrimSpace(args.Type))
		if t == domain.TagRating {
			return nil, errors.New("listing rating tags via MCP is forbidden")
		}
		if !t.Valid() {
			return nil, fmt.Errorf("invalid tag type %q", args.Type)
		}
		typPtr = &t
	}
	if args.Prefix != "" || !s.Principal.IsAdmin() {
		var types []domain.TagType
		if typPtr != nil {
			types = []domain.TagType{*typPtr}
		} else {
			types = []domain.TagType{domain.TagAuthor, domain.TagWork, domain.TagCharacter, domain.TagCustom}
		}
		return s.App.Suggest(ctx, s.Principal, args.Prefix, types, args.Limit)
	}
	tags, err := s.App.Tags(ctx, s.Principal, typPtr, "", args.Limit)
	if err != nil {
		return nil, err
	}
	filtered := make([]domain.Tag, 0, len(tags))
	for _, t := range tags {
		if t.Type != domain.TagRating {
			filtered = append(filtered, t)
		}
	}
	return filtered, nil
}

func (s *Server) toolCreateTag(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Type domain.TagType `json:"type"`
		Name string         `json:"name"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.Type == domain.TagRating {
		return nil, errors.New("creating rating tags via MCP is forbidden")
	}
	if !args.Type.Valid() {
		return nil, fmt.Errorf("invalid tag type %q", args.Type)
	}
	if strings.TrimSpace(args.Name) == "" {
		return nil, errors.New("name is required")
	}
	return s.App.CreateTag(ctx, s.Principal, args.Type, strings.TrimSpace(args.Name))
}

func (s *Server) toolApplyModelTags(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ModelID     domain.ModelID `json:"modelId"`
		AddTags     []domain.TagID `json:"addTags"`
		RemoveTags  []domain.TagID `json:"removeTags"`
		DisplayName *string        `json:"displayName"`
		Notes       *string        `json:"notes"`
		DryRun      bool           `json:"dryRun"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.ModelID == "" {
		return nil, errors.New("modelId is required")
	}
	detail, err := s.App.ModelDetail(ctx, s.Principal, args.ModelID)
	if err != nil {
		return nil, err
	}
	if args.DryRun {
		return map[string]any{
			"dryRun":      true,
			"modelId":     detail.ID,
			"displayName": detail.DisplayName,
			"rowVersion":  detail.RowVersion,
			"addTags":     args.AddTags,
			"removeTags":  args.RemoveTags,
		}, nil
	}
	return s.App.PatchModel(ctx, s.Principal, detail.ID, detail.RowVersion, app.PatchRequest{
		DisplayName: args.DisplayName,
		AddTags:     args.AddTags,
		RemoveTags:  args.RemoveTags,
		Notes:       args.Notes,
	})
}

func (s *Server) toolBulkTagModels(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		ModelIDs   []domain.ModelID `json:"modelIds"`
		AddTags    []domain.TagID   `json:"addTags"`
		RemoveTags []domain.TagID   `json:"removeTags"`
		DryRun     bool             `json:"dryRun"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if len(args.ModelIDs) == 0 {
		return nil, errors.New("modelIds must not be empty")
	}
	if len(args.ModelIDs) > 100 {
		return nil, errors.New("modelIds exceeds max batch size of 100")
	}
	items := make([]app.BulkTagItem, 0, len(args.ModelIDs))
	for _, id := range args.ModelIDs {
		detail, err := s.App.ModelDetail(ctx, s.Principal, id)
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", id, err)
		}
		items = append(items, app.BulkTagItem{
			ModelID:            detail.ID,
			ExpectedRowVersion: detail.RowVersion,
		})
	}
	if args.DryRun {
		return map[string]any{
			"dryRun":     true,
			"count":      len(items),
			"addTags":    args.AddTags,
			"removeTags": args.RemoveTags,
		}, nil
	}
	return s.App.BulkTag(ctx, s.Principal, app.BulkTagRequest{
		Items:      items,
		AddTags:    args.AddTags,
		RemoveTags: args.RemoveTags,
	})
}

func (s *Server) toolClassifyModel(ctx context.Context, raw json.RawMessage) (any, error) {
	if s.Classifier == nil {
		return nil, errors.New("AI classifier is not configured (set YSMCLOSET_AI_BASE_URL and YSMCLOSET_AI_MODEL)")
	}
	var args struct {
		ModelID         domain.ModelID `json:"modelId"`
		Apply           bool           `json:"apply"`
		AllowCreateTags bool           `json:"allowCreateTags"`
		MinConfidence   float64        `json:"minConfidence"`
		UseVision       *bool          `json:"useVision"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if args.ModelID == "" {
		return nil, errors.New("modelId is required")
	}
	return s.Classifier.ClassifyModel(ctx, s.Principal, args.ModelID, classifier.Options{
		Apply:           args.Apply,
		AllowCreateTags: args.AllowCreateTags,
		MinConfidence:   args.MinConfidence,
		UseVision:       args.UseVision,
	})
}

func hasClassifiableTag(tags []domain.Tag) bool {
	for _, t := range tags {
		if t.Type != domain.TagRating {
			return true
		}
	}
	return false
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "search_models",
			Description: "Search or list visible YSM models in the library. Set untaggedOnly=true to find models lacking non-rating classification tags.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":        map[string]any{"type": "string", "description": "Optional search query"},
					"untaggedOnly": map[string]any{"type": "boolean", "description": "Filter page to models with no author/work/character/custom tags"},
					"limit":        map[string]any{"type": "integer", "description": "Page size (1-100, default 20)"},
					"cursor":       map[string]any{"type": "string", "description": "Opaque pagination cursor from previous response"},
				},
			},
		},
		{
			Name:        "get_model_detail",
			Description: "Get full metadata, tags, version list, and group info for a single visible model.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"modelId"},
				"properties": map[string]any{
					"modelId": map[string]any{"type": "string", "description": "Model ID"},
				},
			},
		},
		{
			Name:        "list_tags",
			Description: "List existing canonical tags (author, work, character, custom) to reuse standard taxonomy before tagging.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"type":   map[string]any{"type": "string", "enum": []string{"author", "work", "character", "custom"}},
					"prefix": map[string]any{"type": "string", "description": "Optional prefix filter"},
					"limit":  map[string]any{"type": "integer", "description": "Max tags to return (default 100)"},
				},
			},
		},
		{
			Name:        "create_tag",
			Description: "Create a new canonical tag (admin only; controlled rating tags are forbidden).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"type", "name"},
				"properties": map[string]any{
					"type": map[string]any{"type": "string", "enum": []string{"author", "work", "character", "custom"}},
					"name": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "apply_model_tags",
			Description: "Add/remove non-rating tags or update displayName/notes on a model with optimistic locking and audit logging.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"modelId"},
				"properties": map[string]any{
					"modelId":     map[string]any{"type": "string"},
					"addTags":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"removeTags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"displayName": map[string]any{"type": "string"},
					"notes":       map[string]any{"type": "string"},
					"dryRun":      map[string]any{"type": "boolean", "description": "Preview without writing to DB"},
				},
			},
		},
		{
			Name:        "bulk_tag_models",
			Description: "Atomically add or remove non-rating tags across up to 100 visible models.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"modelIds"},
				"properties": map[string]any{
					"modelIds":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"addTags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"removeTags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"dryRun":     map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "classify_model",
			Description: "Run the built-in OpenAI-compatible AI classifier on a single model. Defaults to dry-run (apply=false).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"modelId"},
				"properties": map[string]any{
					"modelId":         map[string]any{"type": "string"},
					"apply":           map[string]any{"type": "boolean", "description": "Set true to apply tags meeting minConfidence"},
					"allowCreateTags": map[string]any{"type": "boolean", "description": "Allow admin to create suggested new tags"},
					"minConfidence":   map[string]any{"type": "number", "description": "Minimum confidence threshold (0.0-1.0)"},
					"useVision":       map[string]any{"type": "boolean", "description": "Override multimodal texture vision for this call (defaults to YSMCLOSET_AI_VISION)"},
				},
			},
		},
	}
}
