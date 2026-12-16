package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"
)

// shimCommand forwards to the origin and makes it look far away: every
// response waits for its headers by the delay, and every body flows at the
// rate. It stands where the network would be, for the node's probes and
// hydrations as much as for direct clients, so both see the same origin.
func shimCommand(args []string) error {
	fs := flag.NewFlagSet("shim", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "listen address")
	upstream := fs.String("upstream", "http://origin:80", "the origin's base URL")
	delay := fs.Duration("delay", 50*time.Millisecond, "wait before a response's headers; zero for none")
	mbit := fs.Float64("mbit", 20, "response bandwidth in megabits per second; zero for unlimited")
	fs.Parse(args)
	target, err := url.Parse(*upstream)
	if err != nil || target.Host == "" {
		return fmt.Errorf("invalid upstream %q", *upstream)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.Proxy = nil
	rate := int64(*mbit * 1_000_000 / 8)
	proxy := &httputil.ReverseProxy{
		Transport:     delayingTransport{delay: *delay, base: transport},
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
		},
		ModifyResponse: func(response *http.Response) error {
			if rate > 0 {
				response.Body = &pacedBody{body: response.Body, rate: rate, burst: 256 << 10, remaining: response.ContentLength,
					tokens: 256 << 10, last: time.Now()}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "perf shim: origin unreachable", http.StatusBadGateway)
		},
	}
	fmt.Fprintf(os.Stderr, "perf shim: %s behind %s and %.0f Mbit/s, listening on %s\n", target, *delay, *mbit, *listen)
	server := &http.Server{Addr: *listen, Handler: proxy, ReadHeaderTimeout: time.Minute}
	return server.ListenAndServe()
}

// delayingTransport holds a response's headers back for the delay once the
// origin has produced them.
type delayingTransport struct {
	delay time.Duration
	base  http.RoundTripper
}

func (t delayingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err == nil && t.delay > 0 {
		select {
		case <-time.After(t.delay):
		case <-request.Context().Done():
		}
	}
	return response, err
}

// paceChunk is the smallest worth waiting for: reads of a few bytes would
// turn the rate into a latency of its own.
const paceChunk = 32 << 10

// pacedBody limits how fast a body is read: a bucket that holds a burst and
// refills at the rate, emptied by every byte read. The socket buffers
// absorb the burst, as a link's do, and back-pressure then paces the
// sender.
type pacedBody struct {
	body      io.ReadCloser
	rate      int64 // bytes per second
	burst     int64
	remaining int64 // bytes not read yet; negative when unknown
	tokens    float64
	last      time.Time
}

func (p *pacedBody) refill() {
	now := time.Now()
	p.tokens = min(float64(p.burst), p.tokens+now.Sub(p.last).Seconds()*float64(p.rate))
	p.last = now
}

func (p *pacedBody) Read(buffer []byte) (int, error) {
	if p.remaining == 0 {
		// Nothing is left but the end of the body.
		return p.body.Read(buffer)
	}
	want := int64(paceChunk)
	if p.remaining >= 0 && p.remaining < want {
		want = p.remaining
	}
	for p.tokens < float64(want) {
		time.Sleep(time.Duration((float64(want) - p.tokens) / float64(p.rate) * float64(time.Second)))
		p.refill()
	}
	if int64(len(buffer)) > int64(p.tokens) {
		buffer = buffer[:int64(p.tokens)]
	}
	n, err := p.body.Read(buffer)
	p.tokens -= float64(n)
	p.remaining -= int64(n)
	return n, err
}

func (p *pacedBody) Close() error { return p.body.Close() }
