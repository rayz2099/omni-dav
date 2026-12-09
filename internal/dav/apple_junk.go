package dav

import "strings"

var appleJunkExactNames = map[string]struct{}{
	".DS_Store":             {},
	".Spotlight-V100":       {},
	".Trashes":              {},
	".fseventsd":            {},
	".TemporaryItems":       {},
	".localized":            {},
	".ql_disablethumbnails": {},
	".ql_disablecache":      {},
	".metadata_never_index": {},
	"Icon\r":                {},
}

var windowsJunkLowerNames = map[string]struct{}{
	"desktop.ini": {},
	"thumbs.db":   {},
}

// isAppleJunkPath 判断路径是否包含 macOS Finder/QuickLook/Spotlight 与 Windows 资源管理器（desktop.ini / Thumbs.db）自动探测或生成的系统元数据文件名。
// 在 WebDAV 层直接短路拦截这些路径，可防止桌面文件管理器每次打开目录都向百度网盘发起大量无效 Stat/Put 请求。
func isAppleJunkPath(p string) bool {
	cleaned := cleanPOSIX(p)
	if cleaned == "/" {
		return false
	}
	for seg := range strings.SplitSeq(strings.TrimPrefix(cleaned, "/"), "/") {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "._") {
			return true
		}
		if _, ok := appleJunkExactNames[seg]; ok {
			return true
		}
		if _, ok := windowsJunkLowerNames[strings.ToLower(seg)]; ok {
			return true
		}
	}
	return false
}
