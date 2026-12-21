// Command phone hosts the branch's WebRTC client in a standalone Windows
// window. No local HTTP listener, native JS bindings or SIP secrets in flags.
package main

import (
	"flag"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	webview "github.com/jchv/go-webview2"
)

func phoneURL(server string) string {
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())) {
		return ""
	}
	u.Path = "/phone.html"
	return u.String()
}

func main() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	server := flag.String("server", "http://127.0.0.1:18080", "branch HTTP(S) origin")
	flag.Parse()
	view := newPhoneWindow()
	if view == nil {
		return
	}
	defer view.Destroy()
	if target := phoneURL(*server); target != "" {
		view.Navigate(target)
	} else {
		view.SetHtml("<meta charset=utf-8><p>Проверьте адрес АТС «" + html.EscapeString(*server) + "». Укажите HTTPS или локальный HTTP без пути.</p>")
	}
	view.Run()
}

func newPhoneWindow() webview.WebView {
	view := webview.NewWithOptions(webview.WebViewOptions{
		DataPath:  filepath.Join(os.Getenv("LOCALAPPDATA"), "do-zvon", "phone"),
		AutoFocus: true, WindowOptions: webview.WindowOptions{Title: "do-zvon · Телефон", Width: 424, Height: 730, Center: true},
	})
	if view != nil {
		view.SetSize(340, 520, webview.HintMin)
	}
	return view
}
