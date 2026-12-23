package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed all:assets
var embeddedFS embed.FS

var assetsFS fs.FS

func init() {
	sub, err := fs.Sub(embeddedFS, "assets")
	if err != nil {
		panic(err)
	}
	assetsFS = sub
}

type resolvedAsset struct {
	data         []byte
	contentType  string
	gzipped      bool
	cacheControl string
}

func mimeType(ext string) string {
	switch strings.ToLower(ext) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".webmanifest":
		return "application/json; charset=utf-8"
	case ".xml":
		return "application/xml; charset=utf-8"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".webp":
		return "image/webp"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	default:
		return "application/octet-stream"
	}
}

func cacheHeader(rel string) string {
	if strings.HasPrefix(rel, "assets/") ||
		strings.HasPrefix(rel, "fonts/") ||
		strings.HasPrefix(rel, "theme/") ||
		strings.HasPrefix(rel, "article/") {
		return "public, max-age=31536000, immutable"
	}
	if strings.HasSuffix(rel, ".html") {
		return "no-cache"
	}
	return "public, max-age=3600"
}

func readEmbedded(rel string) ([]byte, bool, bool) {
	if rel == "" || rel == "." {
		return nil, false, false
	}
	if data, err := fs.ReadFile(assetsFS, rel); err == nil {
		return data, false, true
	}
	if data, err := fs.ReadFile(assetsFS, rel+".gz"); err == nil {
		return data, true, true
	}
	return nil, false, false
}

func resolveAsset(reqPath string) (resolvedAsset, bool) {
	if idx := strings.IndexByte(reqPath, '?'); idx >= 0 {
		reqPath = reqPath[:idx]
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+reqPath), "/")
	if cleaned == "" {
		cleaned = "index.html"
	}

	if data, gz, ok := readEmbedded(cleaned); ok {
		return resolvedAsset{
			data:         data,
			contentType:  mimeType(path.Ext(cleaned)),
			gzipped:      gz,
			cacheControl: cacheHeader(cleaned),
		}, true
	}

	// Serve compressed .webp siblings transparently for article .gif/.jpg/.png URLs.
	if strings.HasPrefix(cleaned, "article/") {
		ext := strings.ToLower(path.Ext(cleaned))
		if ext == ".gif" || ext == ".jpg" || ext == ".jpeg" || ext == ".png" {
			webpPath := strings.TrimSuffix(cleaned, path.Ext(cleaned)) + ".webp"
			if data, gz, ok := readEmbedded(webpPath); ok {
				return resolvedAsset{
					data:         data,
					contentType:  "image/webp",
					gzipped:      gz,
					cacheControl: cacheHeader(webpPath),
				}, true
			}
		}
	}

	// SPA route fallback for extensionless paths.
	if path.Ext(cleaned) == "" {
		for _, candidate := range []string{
			path.Join(cleaned, "index.html"),
			"index.html",
			"_shell.html",
		} {
			if data, gz, ok := readEmbedded(candidate); ok {
				return resolvedAsset{
					data:         data,
					contentType:  "text/html; charset=utf-8",
					gzipped:      gz,
					cacheControl: "no-cache",
				}, true
			}
		}
	}

	return resolvedAsset{}, false
}

func gunzip(data []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func writeResponse(w io.Writer, status string, contentType string, cacheControl string, gzipped bool, body []byte, sendBody bool, keepAlive bool) error {
	var hdr strings.Builder
	hdr.WriteString("HTTP/1.1 ")
	hdr.WriteString(status)
	hdr.WriteString("\r\nContent-Type: ")
	hdr.WriteString(contentType)
	hdr.WriteString("\r\nContent-Length: ")
	hdr.WriteString(strconv.Itoa(len(body)))
	if cacheControl != "" {
		hdr.WriteString("\r\nCache-Control: ")
		hdr.WriteString(cacheControl)
	}
	if gzipped {
		hdr.WriteString("\r\nContent-Encoding: gzip\r\nVary: Accept-Encoding")
	}
	if keepAlive {
		hdr.WriteString("\r\nConnection: keep-alive")
	} else {
		hdr.WriteString("\r\nConnection: close")
	}
	hdr.WriteString("\r\n\r\n")

	if _, err := io.WriteString(w, hdr.String()); err != nil {
		return err
	}
	if sendBody && len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	return nil
}

func handleConn(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReaderSize(conn, 4096)

	for {
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		reqLine, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		reqLine = strings.TrimRight(reqLine, "\r\n")
		if reqLine == "" {
			continue
		}

		parts := strings.SplitN(reqLine, " ", 3)
		if len(parts) != 3 {
			_ = writeResponse(conn, "400 Bad Request", "text/plain; charset=utf-8", "", false, []byte("Bad Request\n"), true, false)
			return
		}

		method, target, proto := parts[0], parts[1], parts[2]
		acceptGzip := false
		keepAlive := proto == "HTTP/1.1"

		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if colon := strings.IndexByte(line, ':'); colon > 0 {
				key := strings.ToLower(strings.TrimSpace(line[:colon]))
				val := strings.ToLower(strings.TrimSpace(line[colon+1:]))
				switch key {
				case "accept-encoding":
					acceptGzip = strings.Contains(val, "gzip")
				case "connection":
					if strings.Contains(val, "close") {
						keepAlive = false
					} else if strings.Contains(val, "keep-alive") {
						keepAlive = true
					}
				}
			}
		}

		_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if method != "GET" && method != "HEAD" {
			_ = writeResponse(conn, "405 Method Not Allowed", "text/plain; charset=utf-8", "", false, []byte("Method Not Allowed\n"), method != "HEAD", keepAlive)
			if !keepAlive {
				return
			}
			continue
		}

		asset, ok := resolveAsset(target)
		if !ok {
			_ = writeResponse(conn, "404 Not Found", "text/plain; charset=utf-8", "no-cache", false, []byte("Not Found\n"), method != "HEAD", keepAlive)
			if !keepAlive {
				return
			}
			continue
		}

		body := asset.data
		sendGzip := asset.gzipped
		if asset.gzipped && !acceptGzip {
			plain, err := gunzip(asset.data)
			if err != nil {
				_ = writeResponse(conn, "500 Internal Server Error", "text/plain; charset=utf-8", "no-cache", false, []byte("Internal Error\n"), method != "HEAD", false)
				return
			}
			body = plain
			sendGzip = false
		}

		if err := writeResponse(conn, "200 OK", asset.contentType, asset.cacheControl, sendGzip, body, method != "HEAD", keepAlive); err != nil {
			return
		}
		if !keepAlive {
			return
		}
	}
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	}
	if cmd != nil {
		_ = cmd.Start()
	}
}

func parseArgs(args []string, host *string, port *int, openBrowserFlag *bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-open" || arg == "--open":
			*openBrowserFlag = true
		case arg == "-h" || arg == "--help" || arg == "-help":
			_, _ = os.Stdout.WriteString("Usage: fiirman [-host 127.0.0.1] [-port 3000] [-open]\n")
			os.Exit(0)
		case (arg == "-host" || arg == "--host") && i+1 < len(args):
			i++
			*host = args[i]
		case strings.HasPrefix(arg, "-host="):
			*host = strings.TrimPrefix(arg, "-host=")
		case strings.HasPrefix(arg, "--host="):
			*host = strings.TrimPrefix(arg, "--host=")
		case (arg == "-port" || arg == "--port" || arg == "-p") && i+1 < len(args):
			i++
			if p, err := strconv.Atoi(args[i]); err == nil && p > 0 && p <= 65535 {
				*port = p
			} else {
				_, _ = os.Stderr.WriteString("invalid port: " + args[i] + "\n")
				os.Exit(2)
			}
		case strings.HasPrefix(arg, "-port="):
			val := strings.TrimPrefix(arg, "-port=")
			if p, err := strconv.Atoi(val); err == nil && p > 0 && p <= 65535 {
				*port = p
			} else {
				_, _ = os.Stderr.WriteString("invalid port: " + val + "\n")
				os.Exit(2)
			}
		case strings.HasPrefix(arg, "--port="):
			val := strings.TrimPrefix(arg, "--port=")
			if p, err := strconv.Atoi(val); err == nil && p > 0 && p <= 65535 {
				*port = p
			} else {
				_, _ = os.Stderr.WriteString("invalid port: " + val + "\n")
				os.Exit(2)
			}
		}
	}
}

func main() {
	host := "127.0.0.1"
	port := 3000
	if envPort := os.Getenv("PORT"); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil && p > 0 && p <= 65535 {
			port = p
		}
	}
	openFlag := false
	parseArgs(os.Args[1:], &host, &port, &openFlag)

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_, _ = os.Stderr.WriteString("failed to listen on " + addr + ": " + err.Error() + "\n")
		os.Exit(1)
	}

	url := "http://" + ln.Addr().String()
	_, _ = os.Stdout.WriteString("fiirman.my.id running at " + url + "\n")

	if openFlag {
		openBrowser(url)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go handleConn(conn)
	}
}
