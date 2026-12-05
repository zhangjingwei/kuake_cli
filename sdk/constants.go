package sdk

// 域名常量
const (
	PAN_DOMAIN     = "https://pan.quark.cn"      // 主要用于用户信息获取
	DRIVE_DOMAIN   = "https://drive-pc.quark.cn" // 主要用于大部分API请求
	DRIVE_H_DOMAIN = "https://drive-h.quark.cn"  // save_share_file部分请求
)

// 会话状态
const (
	// CONFIG_ENDPOINT 低权限端点。请求它不会产生业务副作用，
	// 且服务端会在请求缺少 __puus 时于响应中下发新值（见 RefreshPuus）。
	CONFIG_ENDPOINT = "/1/clouddrive/config"
)

// 用户信息
const (
	USER_INFO   = "/account/info"
	MEMBER_INFO = "/1/clouddrive/member" // 会员与容量信息（返回 use_capacity / total_capacity）
)

// 文件上传
const (
	FILE_UPLOAD_PRE    = "/1/clouddrive/file/upload/pre"
	FILE_UPDATE_HASH   = "/1/clouddrive/file/update/hash"
	FILE_UPLOAD_AUTH   = "/1/clouddrive/file/upload/auth"
	FILE_UPLOAD_FINISH = "/1/clouddrive/file/upload/finish"
)

// 文件下载
const (
	FILE_DOWNLOAD = "/1/clouddrive/file/download"
)

// 文件列表
const (
	FILE_SORT = "/1/clouddrive/file/sort"
)

// 文件操作
const (
	FILE_MOVE     = "/1/clouddrive/file/move"
	FILE_COPY     = "/1/clouddrive/file/copy"
	FILE_RENAME   = "/1/clouddrive/file/rename"
	FILE_DELETE   = "/1/clouddrive/file/delete"
	CREATE_FOLDER = "/1/clouddrive/file"
)

// 内容分享
const (
	SHARE               = "/1/clouddrive/share"
	SHARE_PASSWORD      = "/1/clouddrive/share/password"
	SHARE_DELETE        = "/1/clouddrive/share/delete"
	SHARE_MYPAGE_DETAIL = "/1/clouddrive/share/mypage/detail"
)

// 任务状态
const (
	TASK = "/1/clouddrive/task"
)

// 保存分享内容
const (
	SHARE_SHAREPAGE_TOKEN  = "/1/clouddrive/share/sharepage/token"
	SHARE_SHAREPAGE_DETAIL = "/1/clouddrive/share/sharepage/detail"
	SHARE_SHAREPAGE_SAVE   = "/1/clouddrive/share/sharepage/save"
)
