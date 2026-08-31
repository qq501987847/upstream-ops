package gateway

import (
	"fmt"
	"html/template"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	// ClientDownloadDirEnv 可覆盖本站客户端安装包目录。
	ClientDownloadDirEnv = "UPSTREAM_OPS_CLIENT_DOWNLOAD_DIR"
	// DefaultClientDownloadDir 供未经过 cmd/server 组装的测试和嵌入调用使用。
	DefaultClientDownloadDir = "data/client-downloads"

	ClientLinuxArtifact   = "UpstreamOps-Client-linux-amd64.AppImage"
	ClientWindowsArtifact = "UpstreamOps-Client-windows-x64-setup.exe"
)

type clientDownloadArtifact struct {
	FileName  string
	Label     string
	Platform  string
	MediaType string
}

var clientDownloadArtifacts = []clientDownloadArtifact{
	{
		FileName:  ClientWindowsArtifact,
		Label:     "下载 Windows 安装包",
		Platform:  "Windows 10/11 x64",
		MediaType: "application/vnd.microsoft.portable-executable",
	},
	{
		FileName:  ClientLinuxArtifact,
		Label:     "下载 Linux AppImage",
		Platform:  "Linux x86_64",
		MediaType: "application/octet-stream",
	},
}

type clientDownloadArtifactView struct {
	FileName string
	Label    string
	Platform string
	Size     string
}

type clientDownloadPageData struct {
	Artifacts []clientDownloadArtifactView
}

var clientDownloadPageTemplate = template.Must(template.New("client-downloads").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>火灵连接器下载</title>
  <style>
    :root{color-scheme:light dark;font-family:Inter,"PingFang SC","Microsoft YaHei",sans-serif;background:#f5f6f7;color:#17191c}
    *{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;background:#f5f6f7}
    main{width:min(680px,100%);border:1px solid #d8dce1;background:#fff;padding:28px;box-shadow:4px 4px 0 #d8dce1}
    h1{margin:0;font-size:24px;letter-spacing:0}p{margin:8px 0 0;color:#626973;font-size:14px;line-height:1.6}
    ul{display:grid;gap:12px;margin:24px 0 0;padding:0;list-style:none}li{display:flex;align-items:center;justify-content:space-between;gap:18px;border-top:1px solid #e4e7eb;padding-top:16px}
    span{display:block}.platform{font-weight:650}.meta{margin-top:4px;color:#727982;font-size:12px}
    a{display:inline-flex;min-height:42px;align-items:center;justify-content:center;background:#17191c;color:#fff;padding:0 15px;text-decoration:none;font-size:13px;font-weight:650;white-space:nowrap}
    .empty{margin-top:24px;border-top:1px solid #e4e7eb;padding-top:18px;color:#8a2d2d}
    @media(max-width:520px){main{padding:22px}li{align-items:stretch;flex-direction:column}a{width:100%}}
    @media(prefers-color-scheme:dark){:root,body{background:#111315;color:#f3f4f6}main{border-color:#3b4047;background:#191c20;box-shadow:4px 4px 0 #30353b}p,.meta{color:#aeb4bd}li,.empty{border-color:#343941}a{background:#f3f4f6;color:#15171a}}
  </style>
</head>
<body>
  <main>
    <h1>火灵连接器</h1>
    <p>选择与你的系统对应的安装包。安装后使用管理员提供的 Base URL 和 API Key 连接。</p>
    {{if .Artifacts}}<ul>{{range .Artifacts}}
      <li><div><span class="platform">{{.Platform}}</span><span class="meta">{{.FileName}} · {{.Size}}</span></div><a href="/downloads/upstreamops-client/{{.FileName}}">{{.Label}}</a></li>
    {{end}}</ul>{{else}}<p class="empty">本站安装包正在准备中，请使用门户中的 GitHub 备用下载。</p>{{end}}
  </main>
</body>
</html>`))

// SetClientDownloadDir 设置本站安装包目录。目录不由 HTTP 创建或写入。
func (s *Service) SetClientDownloadDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = DefaultClientDownloadDir
	}
	s.mu.Lock()
	s.clientDownloadDir = filepath.Clean(dir)
	s.mu.Unlock()
}

func (rt *Runtime) clientDownloadsDir() string {
	rt.mu.RLock()
	dir := rt.clientDownloadDir
	rt.mu.RUnlock()
	if strings.TrimSpace(dir) == "" {
		return DefaultClientDownloadDir
	}
	return dir
}

// HandleClientDownloadIndex 展示本站已部署的固定客户端安装包。
func (rt *Runtime) HandleClientDownloadIndex(c *gin.Context) {
	artifacts := make([]clientDownloadArtifactView, 0, len(clientDownloadArtifacts))
	for _, artifact := range clientDownloadArtifacts {
		info, err := os.Stat(filepath.Join(rt.clientDownloadsDir(), artifact.FileName))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		artifacts = append(artifacts, clientDownloadArtifactView{
			FileName: artifact.FileName,
			Label:    artifact.Label,
			Platform: artifact.Platform,
			Size:     formatClientArtifactSize(info.Size()),
		})
	}

	c.Header("Cache-Control", "no-store")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Type", "text/html; charset=utf-8")
	if c.Request.Method == http.MethodHead {
		c.Status(http.StatusOK)
		return
	}
	c.Status(http.StatusOK)
	_ = clientDownloadPageTemplate.Execute(c.Writer, clientDownloadPageData{Artifacts: artifacts})
}

// HandleClientDownloadArtifact 只提供白名单中的固定文件名，拒绝任意路径读取。
func (rt *Runtime) HandleClientDownloadArtifact(c *gin.Context) {
	requested := c.Param("artifact")
	var selected *clientDownloadArtifact
	for i := range clientDownloadArtifacts {
		if requested == clientDownloadArtifacts[i].FileName {
			selected = &clientDownloadArtifacts[i]
			break
		}
	}
	if selected == nil {
		c.Status(http.StatusNotFound)
		return
	}

	file, err := os.Open(filepath.Join(rt.clientDownloadsDir(), selected.FileName))
	if err != nil {
		if os.IsNotExist(err) {
			c.Status(http.StatusNotFound)
		} else {
			c.Status(http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		c.Status(http.StatusNotFound)
		return
	}

	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": selected.FileName})
	c.Header("Cache-Control", "public, max-age=300")
	c.Header("Content-Disposition", disposition)
	c.Header("Content-Type", selected.MediaType)
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, selected.FileName, info.ModTime(), file)
}

func formatClientArtifactSize(size int64) string {
	const mb = 1024 * 1024
	if size < mb {
		return fmt.Sprintf("%.1f KB", float64(size)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(size)/mb)
}
