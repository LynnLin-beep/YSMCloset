package app

import "github.com/LynnLin-beep/YSMCloset/internal/textnorm"

// normalizeForTag 生成标签规范名。与检索键共用 internal/textnorm 的唯一实现，
// 避免同一标签在不同入口被归一成不同字符串（设计稿 §4.1）。
func normalizeForTag(name string) string { return textnorm.Normalize(name) }
