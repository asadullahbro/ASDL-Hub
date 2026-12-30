package hubplugins

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/pluginsdk"
)

const (
	startTimeout = 15 * time.Second
	stopTimeout  = 5 * time.Second
	stableAfter  = 10 * time.Minute // after this long a crash is a new problem, not the same one again
	maxBackoff   = time.Minute
)

// process is one run of a plugin's program.
type process struct {
	cmd    *exec.Cmd
	stdin  io.Closer
	tools  *http.Server // the plugin's way to the Hub's tools
	folder string       // the sockets
	socket string
	client *http.Client
	exited chan struct{}
}

// spawn starts rec's program and waits until it is ready.
func (m *Manager) spawn(rec *models.HubPlugin) (*process, error) {
	program := filepath.Join(m.dir, rec.File)
	sum, err := sha256File(program)
	if err != nil {
		return nil, errors.New("its program is missing; remove the plugin and install it again")
	}
	if sum != rec.SHA256 {
		return nil, errors.New("its program was changed on disk, so it was not started; remove the plugin and install it again")
	}
	// Only the Hub's user can open this folder. It is a short path because socket paths may not be long.
	folder, err := os.MkdirTemp("", "asdl-plugin-")
	if err != nil {
		return nil, err
	}
	p := &process{folder: folder, socket: filepath.Join(folder, "plugin.sock"), exited: make(chan struct{})}
	p.client = pluginsdk.UnixClient(p.socket)
	hubSocket := filepath.Join(folder, "hub.sock")
	l, err := net.Listen("unix", hubSocket)
	if err != nil {
		os.RemoveAll(folder)
		return nil, err
	}
	p.tools = &http.Server{Handler: m.toolServer(rec), ReadHeaderTimeout: 10 * time.Second}
	go p.tools.Serve(l)

	p.cmd = exec.Command(program)
	p.cmd.Dir = folder
	// Not the Hub's environment: that has the database password and the keys.
	p.cmd.Env = []string{"PATH=/usr/bin:/bin", "GOMEMLIMIT=64MiB", pluginsdk.EnvPluginSocket + "=" + p.socket, pluginsdk.EnvHubSocket + "=" + hubSocket}
	out := &lineLogger{prefix: "🧩 " + rec.ID + ": "}
	p.cmd.Stdout, p.cmd.Stderr = out, out
	stdin, err := p.cmd.StdinPipe()
	if err == nil {
		p.stdin = stdin
		err = p.cmd.Start()
	}
	if err != nil {
		p.tools.Close()
		os.RemoveAll(folder)
		return nil, fmt.Errorf("could not start: %w", err)
	}
	go func() {
		p.cmd.Wait()
		p.tools.Close()
		os.RemoveAll(folder)
		close(p.exited)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	for pluginsdk.Do(ctx, p.client, http.MethodGet, "/health", nil, nil) != nil {
		select {
		case <-p.exited:
			return nil, errors.New("stopped right after it started; the Hub's log says why")
		case <-ctx.Done():
			p.stop()
			return nil, errors.New("did not start in time")
		case <-time.After(50 * time.Millisecond):
		}
	}
	start := pluginsdk.Start{PublicURL: m.publicURL(&rec.Manifest), Settings: toMap(rec.Settings), State: toMap(rec.State)}
	if err := pluginsdk.Do(ctx, p.client, http.MethodPost, "/start", start, nil); err != nil {
		p.stop()
		return nil, err
	}
	return p, nil
}

func (p *process) stop() {
	p.stdin.Close()
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
	case <-time.After(stopTimeout):
		p.cmd.Process.Kill()
		<-p.exited
	}
}

// toolServer lets one plugin use the Hub's tools, within the scopes it was installed with.
func (m *Manager) toolServer(rec *models.HubPlugin) http.Handler {
	id, scopes := rec.ID, rec.Manifest.Scopes
	mux := http.NewServeMux()
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.CallRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			pluginsdk.Reply(w, nil, err)
			return
		}
		who := "plugin:" + id
		if req.User != "" {
			who += ":" + req.User
		}
		res, err := m.call(who, scopes, req.Tool, req.Args)
		pluginsdk.Reply(w, res, err)
	})
	return mux
}

// runner keeps a plugin running until it is told to stop.
type runner struct {
	quit chan struct{}
	done chan struct{}

	mu   sync.Mutex
	proc *process
	err  error // why it isn't running
}

func (r *runner) state() (*process, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.proc, r.err
}

func (r *runner) set(p *process, err error) {
	r.mu.Lock()
	r.proc, r.err = p, err
	r.mu.Unlock()
}

// start runs rec's program and keeps it running. If the first start fails it is only tried again with retry.
func (m *Manager) start(rec *models.HubPlugin, retry bool) error {
	p, err := m.spawn(rec)
	r := &runner{quit: make(chan struct{}), done: make(chan struct{}), proc: p, err: err}
	m.mu.Lock()
	m.runners[rec.ID] = r
	m.mu.Unlock()
	if err != nil {
		log.Printf("⚠️ Plugin %s: %v", rec.ID, err)
		if retry {
			go m.keepRunning(rec.ID, r)
		} else {
			close(r.done)
		}
		return fmt.Errorf("%s %w", rec.Manifest.Name, err)
	}
	log.Printf("🧩 Plugin %s %s is running", rec.ID, rec.Manifest.Version)
	go m.keepRunning(rec.ID, r)
	return nil
}

func (m *Manager) keepRunning(id string, r *runner) {
	defer close(r.done)
	wait, since := time.Second, time.Now()
	for {
		p, _ := r.state()
		if p != nil {
			select {
			case <-r.quit:
				p.stop()
				r.set(nil, nil)
				return
			case <-p.exited:
			}
			if time.Since(since) > stableAfter {
				wait = time.Second
			}
			log.Printf("⚠️ Plugin %s stopped by itself; starting it again in %s", id, wait)
			r.set(nil, errors.New("stopped by itself and is being started again"))
		}
		select {
		case <-r.quit:
			r.set(nil, nil)
			return
		case <-time.After(wait / m.hurry):
		}
		wait = min(wait*2, maxBackoff)
		rec := m.load(id)
		if rec == nil {
			return
		}
		p, err := m.spawn(rec)
		if err != nil {
			log.Printf("⚠️ Plugin %s: %v", id, err)
		}
		r.set(p, err)
		since = time.Now()
	}
}

// stop ends id's program and waits for it.
func (m *Manager) stop(id string) {
	m.mu.Lock()
	r := m.runners[id]
	delete(m.runners, id)
	m.mu.Unlock()
	if r != nil {
		close(r.quit)
		<-r.done
	}
}

func (m *Manager) process(id string) (*process, error) {
	m.mu.Lock()
	r := m.runners[id]
	m.mu.Unlock()
	if r == nil {
		return nil, nil
	}
	return r.state()
}

// lineLogger writes a program's output to the Hub's log, line by line.
type lineLogger struct {
	prefix string
	buf    []byte
}

func (l *lineLogger) Write(b []byte) (int, error) {
	l.buf = append(l.buf, b...)
	for {
		n, line, _ := bufio.ScanLines(l.buf, len(l.buf) > 8<<10)
		if n == 0 {
			return len(b), nil
		}
		log.Print(l.prefix + string(line))
		l.buf = l.buf[n:]
	}
}
