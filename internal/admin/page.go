package admin

import _ "embed"

// pageHTML 是监控页的静态外壳；数据全部由 /admin/api/* 轮询填充。
//
//go:embed page.html
var pageHTML string
