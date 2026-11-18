package ingest

import "github.com/ysm-model-manager/ymm/internal/textnorm"

// normalizeKey 与标签规范名、检索键共用同一归一实现。
func normalizeKey(s string) string { return textnorm.Normalize(s) }
