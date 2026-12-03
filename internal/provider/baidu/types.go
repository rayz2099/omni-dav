package baidu

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// ProviderName 为百度网盘驱动在 TokenStore 与日志中的唯一标识。
	ProviderName = "baidu"
	// DefaultAPIBase 为百度网盘开放平台核心业务接口域名。
	DefaultAPIBase = "https://pan.baidu.com"
	// DefaultOAuthBase 为百度官方 OAuth2 鉴权与设备码接口域名。
	DefaultOAuthBase = "https://openapi.baidu.com"
	// DefaultOnlineAPIURL 为 OpenList 托管的在线 Token 刷新服务地址。
	DefaultOnlineAPIURL = "https://api.oplist.org/baiduyun/renewapi"
	// DefaultUploadBase 为 locateupload 协商失败时使用的 PCS 官方备用上传域名。
	DefaultUploadBase = "https://d.pcs.baidu.com"
	// DefaultUserAgent 为百度网盘 OpenAPI 与直链下载要求携带的标准 User-Agent。
	DefaultUserAgent = "pan.baidu.com"
	// DefaultListLimit 为百度 list 接口单页允许拉取的最大条目数，按最大页宽拉取可降低大目录翻页 QPS。
	DefaultListLimit = 1000
	// DefaultUploadAppID 为百度 PCS locateupload/superfile2 接口约定的应用标识。
	DefaultUploadAppID = "250528"

	// SliceMD5Size 为百度 precreate 要求计算的首片校验长度（固定前 256KB）。
	SliceMD5Size int64 = 256 * 1024
	// PartSizeNormal 为普通非会员账号默认分片大小（4MB）。
	PartSizeNormal int64 = 4 * 1024 * 1024
	// PartSizeVIP 为普通 VIP 账号默认分片大小（16MB）。
	PartSizeVIP int64 = 16 * 1024 * 1024
	// PartSizeSVIP 为超级会员 SVIP 账号默认分片大小（32MB）。
	PartSizeSVIP int64 = 32 * 1024 * 1024

	// DefaultTokenValidity 为在线 API 未返回 expires_in 时的兜底有效期（百度 OAuth2 常规为 30 天）。
	DefaultTokenValidity = 30 * 24 * time.Hour
)

var (
	// ErrBaiduEmptyFilesNotAllowed 表示百度网盘 OpenAPI 明确禁止上传 0 字节空文件。
	ErrBaiduEmptyFilesNotAllowed = errors.New("baidu: empty files are not allowed")
	// ErrBaiduUploadIDExpired 表示分片上传会话 uploadid 已失效或过期，需重新 precreate。
	ErrBaiduUploadIDExpired = errors.New("baidu: uploadid invalid or expired")
)

// APIError 封装百度网盘 OpenAPI 或 PCS 返回的结构化错误，保留业务 errno 与 HTTP 状态便于显式排查和精确重试。
type APIError struct {
	Endpoint  string
	HTTPCode  int
	Errno     int
	ErrMsg    string
	RequestID string
}

// Error 格式化输出完整上下文，确保上层日志与错误链不丢失 errno 与接口名。
func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Errno != 0 {
		return fmt.Sprintf("baidu api %s failed: errno=%d msg=%q http=%d req_id=%s",
			e.Endpoint, e.Errno, e.ErrMsg, e.HTTPCode, e.RequestID)
	}
	return fmt.Sprintf("baidu api %s failed: http=%d msg=%q req_id=%s",
		e.Endpoint, e.HTTPCode, e.ErrMsg, e.RequestID)
}

// IsTokenExpired 判断是否为凭证过期或非法错误码，用于触发 singleflight 强制续期。
func (e *APIError) IsTokenExpired() bool {
	if e == nil {
		return false
	}
	switch e.Errno {
	case 111, -6, 20016, 20017:
		return true
	default:
		return false
	}
}

// IsRateLimited 判断是否为频控或系统繁忙错误，用于触发有上限的指数退避重试。
func (e *APIError) IsRateLimited() bool {
	if e == nil {
		return false
	}
	if e.HTTPCode == http.StatusTooManyRequests {
		return true
	}
	switch e.Errno {
	case 31034, 31066:
		return true
	default:
		return false
	}
}

// IsNotFound 判断远端是否报告目标文件或目录不存在。
func (e *APIError) IsNotFound() bool {
	return e != nil && e.Errno == -9
}

// IsAlreadyExists 判断远端是否报告目标文件或目录已存在。
func (e *APIError) IsAlreadyExists() bool {
	return e != nil && e.Errno == -8
}

// IsUploadIDExpired 检测分片上传返回的错误是否指向 uploadid 失效/过期/不存在。
// 百度 PCS 对该状态同时可能返回特定错误码或纯文本提示，因此需双维度识别以触发重协商。
func (e *APIError) IsUploadIDExpired() bool {
	if e == nil {
		return false
	}
	if e.Errno == 31299 || e.Errno == 31364 {
		return true
	}
	lower := strings.ToLower(e.ErrMsg)
	if !strings.Contains(lower, "uploadid") && !strings.Contains(lower, "upload id") {
		return false
	}
	return strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "expired") ||
		strings.Contains(lower, "expire") ||
		strings.Contains(lower, "not found")
}

// baseResp 兼容 xpan（errno/errmsg）与 pcs（error_code/error_msg）两套错误字段约定。
type baseResp struct {
	Errno     int             `json:"errno"`
	ErrMsg    string          `json:"errmsg"`
	ErrorCode int             `json:"error_code"`
	ErrorMsg  string          `json:"error_msg"`
	RequestID json.RawMessage `json:"request_id"`
}

func (b baseResp) effectiveErr() (int, string) {
	if b.Errno != 0 {
		return b.Errno, b.ErrMsg
	}
	if b.ErrorCode != 0 {
		return b.ErrorCode, b.ErrorMsg
	}
	return 0, ""
}

func requestIDString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	return strings.Trim(trimmed, `"`)
}

// UInfoResp 表示 /rest/2.0/xpan/nas?method=uinfo 返回的账号等级信息，用于推导上传分片大小。
type UInfoResp struct {
	baseResp
	BaiduName   string `json:"baidu_name"`
	NetdiskName string `json:"netdisk_name"`
	AvatarURL   string `json:"avatar_url"`
	VIPType     int    `json:"vip_type"`
	UK          int64  `json:"uk"`
}

// FileItem 描述百度网盘目录列举返回的单个文件或子目录条目。
type FileItem struct {
	FsID           uint64 `json:"fs_id"`
	Path           string `json:"path"`
	ServerFilename string `json:"server_filename"`
	Size           int64  `json:"size"`
	ServerMtime    int64  `json:"server_mtime"`
	ServerCtime    int64  `json:"server_ctime"`
	LocalMtime     int64  `json:"local_mtime"`
	LocalCtime     int64  `json:"local_ctime"`
	IsDir          int    `json:"isdir"`
	Category       int    `json:"category"`
	MD5            string `json:"md5"`
	DirEmpty       int    `json:"dir_empty"`
}

// ListResp 表示 /rest/2.0/xpan/file?method=list 的单页响应。
type ListResp struct {
	baseResp
	GuidInfo string     `json:"guid_info"`
	List     []FileItem `json:"list"`
}

// FileMetaItem 描述 filemetas 接口返回的文件详情及临时直链 dlink。
type FileMetaItem struct {
	FsID        uint64 `json:"fs_id"`
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	IsDir       int    `json:"isdir"`
	MD5         string `json:"md5"`
	DLink       string `json:"dlink"`
	ServerMtime int64  `json:"server_mtime"`
	ServerCtime int64  `json:"server_ctime"`
	LocalMtime  int64  `json:"local_mtime"`
	LocalCtime  int64  `json:"local_ctime"`
}

// FileMetasResp 表示 /rest/2.0/xpan/multimedia?method=filemetas 响应。
type FileMetasResp struct {
	baseResp
	List []FileMetaItem `json:"list"`
}

// PrecreateInfo 表示 precreate 命中秒传时服务端随附的文件元信息。
type PrecreateInfo struct {
	FsID           uint64 `json:"fs_id"`
	Path           string `json:"path"`
	ServerFilename string `json:"server_filename"`
	Size           int64  `json:"size"`
	Ctime          int64  `json:"ctime"`
	Mtime          int64  `json:"mtime"`
	IsDir          int    `json:"isdir"`
	MD5            string `json:"md5"`
}

// PrecreateResp 表示 precreate 接口响应；ReturnType==2 代表秒传命中，无需上传分片。
type PrecreateResp struct {
	baseResp
	Path       string         `json:"path"`
	UploadID   string         `json:"uploadid"`
	ReturnType int            `json:"return_type"`
	BlockList  []int          `json:"block_list"`
	Info       *PrecreateInfo `json:"info"`
}

// LocateServer 兼容 locateupload 返回的对象数组格式（{"server":"https://..."}）。
type LocateServer struct {
	Server string `json:"server"`
}

// LocateUploadResp 兼容不同版本 PCS locateupload 返回的节点域名字段。
type LocateUploadResp struct {
	baseResp
	Host      string         `json:"host"`
	Servers   []LocateServer `json:"servers"`
	Server    []string       `json:"server"`
	BakServer []string       `json:"bak_server"`
	Expire    int64          `json:"expire"`
}

// Superfile2Resp 表示单个分片上传成功后的 MD5 校验回执。
type Superfile2Resp struct {
	baseResp
	MD5     string `json:"md5"`
	PartSeq string `json:"partseq"`
}

// CreateResp 表示 create 接口（创建目录或合并文件）的最终元数据回执。
type CreateResp struct {
	baseResp
	FsID           uint64 `json:"fs_id"`
	MD5            string `json:"md5"`
	ServerFilename string `json:"server_filename"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	Size           int64  `json:"size"`
	Ctime          int64  `json:"ctime"`
	Mtime          int64  `json:"mtime"`
	IsDir          int    `json:"isdir"`
	Category       int    `json:"category"`
}

// FileManagerItem 描述 filemanager move/rename/copy 操作的单个条目参数。
type FileManagerItem struct {
	Path    string `json:"path"`
	Dest    string `json:"dest,omitempty"`
	NewName string `json:"newname,omitempty"`
	OnDup   string `json:"ondup,omitempty"`
}

// FileManagerInfo 描述 filemanager 批量操作逐项执行状态，防止顶层 errno==0 时漏掉子项失败。
type FileManagerInfo struct {
	Errno int    `json:"errno"`
	Path  string `json:"path"`
}

// FileManagerResp 表示 filemanager 接口返回结果。
type FileManagerResp struct {
	baseResp
	TaskID int64             `json:"taskid"`
	Info   []FileManagerInfo `json:"info"`
}

// OAuthTokenResp 兼容百度官方 OAuth2 接口与 OpenList 在线续期接口的 JSON 响应结构。
type OAuthTokenResp struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	Text             string `json:"text"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// DeviceCodeResp 表示百度 OAuth2 Device Code 授权接口返回的用户验证指引与轮询参数。
type DeviceCodeResp struct {
	DeviceCode       string `json:"device_code"`
	UserCode         string `json:"user_code"`
	VerificationURL  string `json:"verification_url"`
	QRCodeURL        string `json:"qrcode_url"`
	ExpiresIn        int64  `json:"expires_in"`
	Interval         int64  `json:"interval"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}
