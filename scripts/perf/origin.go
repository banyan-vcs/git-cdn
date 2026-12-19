package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// gitOrigin serves the bare repositories below a root over smart HTTP. Each
// request runs git http-backend as a CGI program, the way a web server's CGI
// module does. Nothing is cached: every clone and fetch is computed by a
// fresh upload-pack, as at an origin in front of its own cache.
type gitOrigin struct {
	root, prefix, backend string
	env                   []string
}

func originCommand(args []string) error {
	fs := flag.NewFlagSet("origin", flag.ExitOnError)
	listen := fs.String("listen", ":80", "listen address")
	root := fs.String("root", "/srv/git", "directory holding bare repositories")
	prefix := fs.String("prefix", "/git", "URL prefix below which repositories are addressed")
	fs.Parse(args)
	o, err := newGitOrigin(*root, *prefix)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle(o.prefix+"/", o)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	// What answering cost this container: its upload-pack processes are
	// the origin's whole work, so the driver compares it with the node.
	mux.HandleFunc("/statz", statHandler)
	fmt.Fprintf(os.Stderr, "perf origin: repositories below %s at %s, listening on %s\n", o.root, o.prefix, *listen)
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: time.Minute}
	return server.ListenAndServe()
}

func newGitOrigin(root, prefix string) (*gitOrigin, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return nil, fmt.Errorf("find git's exec path: %w", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		return nil, fmt.Errorf("git http-backend: %w", err)
	}
	return &gitOrigin{root: root, prefix: prefix, backend: backend, env: []string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/root", "LANG=C.UTF-8", "TZ=UTC",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	}}, nil
}

func (o *gitOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	info := strings.TrimPrefix(r.URL.Path, o.prefix)
	if !strings.HasPrefix(info, "/") || strings.Contains(info, "..") {
		http.NotFound(w, r)
		return
	}
	env := append(append([]string{}, o.env...),
		"GIT_PROJECT_ROOT="+o.root,
		"GIT_HTTP_EXPORT_ALL=1",
		"PATH_INFO="+info,
		"REQUEST_METHOD="+r.Method,
		"QUERY_STRING="+r.URL.RawQuery,
		"CONTENT_TYPE="+r.Header.Get("Content-Type"),
		"REMOTE_ADDR="+r.RemoteAddr,
		"SERVER_PROTOCOL="+r.Proto,
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_SOFTWARE=git-cdn-perf")
	for header, values := range r.Header {
		// A chunked body arrives decoded; the CGI program must read it to EOF
		// rather than decode it a second time.
		switch strings.ToLower(header) {
		case "transfer-encoding", "content-length", "connection", "host":
			continue
		}
		name := "HTTP_" + strings.ToUpper(strings.ReplaceAll(header, "-", "_"))
		for _, value := range values {
			env = append(env, name+"="+value)
		}
	}
	if r.ContentLength >= 0 {
		env = append(env, "CONTENT_LENGTH="+strconv.FormatInt(r.ContentLength, 10))
	}
	cmd := exec.Command(o.backend)
	cmd.Env = env
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, "git http-backend did not start: "+err.Error(), http.StatusInternalServerError)
		return
	}
	go func() {
		io.Copy(stdin, r.Body)
		stdin.Close()
	}()
	reader := bufio.NewReaderSize(stdout, 64<<10)
	header, err := textproto.NewReader(reader).ReadMIMEHeader()
	if err != nil {
		http.Error(w, "git http-backend returned no header", http.StatusBadGateway)
		cmd.Process.Kill()
		cmd.Wait()
		return
	}
	status := http.StatusOK
	if set := header.Get("Status"); set != "" {
		if code, err := strconv.Atoi(strings.Fields(set)[0]); err == nil {
			status = code
		}
	}
	outHeader := w.Header()
	for name, values := range header {
		if strings.EqualFold(name, "Status") {
			continue
		}
		outHeader[textproto.CanonicalMIMEHeaderKey(name)] = values
	}
	w.WriteHeader(status)
	if buffered := reader.Buffered(); buffered > 0 {
		chunk := make([]byte, buffered)
		io.ReadFull(reader, chunk)
		w.Write(chunk)
	}
	io.CopyBuffer(w, stdout, make([]byte, 256<<10))
	cmd.Wait()
}
