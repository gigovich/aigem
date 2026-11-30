package runner

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/mcp"
	"github.com/gigovich/aigem/internal/search"
)

func TestReleaseProjectRuntimeBoundsMCPShutdown(t *testing.T) {
	oldTimeout := projectRuntimeCloseTimeout
	oldClose := closeProjectRuntimeMCP
	t.Cleanup(func() {
		projectRuntimeCloseTimeout = oldTimeout
		closeProjectRuntimeMCP = oldClose
	})

	projectRuntimeCloseTimeout = 20 * time.Millisecond
	started := make(chan struct{})
	closeProjectRuntimeMCP = func(*mcp.Manager) {
		close(started)
		time.Sleep(200 * time.Millisecond)
	}

	runtime := &ProjectRuntime{Root: t.TempDir(), MCP: &mcp.Manager{}, refs: 1}
	begin := time.Now()
	releaseProjectRuntime(runtime)
	elapsed := time.Since(begin)
	select {
	case <-started:
	default:
		t.Fatal("MCP shutdown was not started")
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("release waited for a slow MCP shutdown: %s", elapsed)
	}
}

func TestReleaseProjectRuntimeClosesMCPOnlyOnce(t *testing.T) {
	oldClose := closeProjectRuntimeMCP
	t.Cleanup(func() { closeProjectRuntimeMCP = oldClose })

	var closes atomic.Int32
	closeProjectRuntimeMCP = func(*mcp.Manager) { closes.Add(1) }
	runtime := &ProjectRuntime{Root: t.TempDir(), MCP: &mcp.Manager{}, refs: 1}

	releaseProjectRuntime(runtime)
	releaseProjectRuntime(runtime)
	if got := closes.Load(); got != 1 {
		t.Fatalf("MCP shutdown count = %d, want 1", got)
	}
}

func TestEvictProjectRuntimeGivesNextAcquireAFreshRuntime(t *testing.T) {
	oldClose := closeProjectRuntimeMCP
	t.Cleanup(func() { closeProjectRuntimeMCP = oldClose })
	var closes atomic.Int32
	closeProjectRuntimeMCP = func(*mcp.Manager) { closes.Add(1) }

	root := t.TempDir()
	acquire := func() *ProjectRuntime {
		t.Helper()
		runtime, _, err := acquireProjectRuntime(context.Background(), root, "test", search.Config{}, false)
		if err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	old := acquire()
	if acquire() != old {
		t.Fatal("a second acquire did not share the cached runtime")
	}
	evictProjectRuntime(root)
	fresh := acquire()
	if fresh == old {
		t.Fatal("acquire after evict returned the evicted runtime")
	}
	releaseProjectRuntime(old)
	if got := closes.Load(); got != 0 {
		t.Fatalf("the evicted runtime closed before its last release (%d closes)", got)
	}
	releaseProjectRuntime(old)
	if got := closes.Load(); got != 1 {
		t.Fatalf("closes after the evicted runtime's last release = %d, want 1", got)
	}
	if acquire() != fresh {
		t.Fatal("releasing the evicted runtime dropped the fresh one from the cache")
	}
	releaseProjectRuntime(fresh)
	releaseProjectRuntime(fresh)
	if got := closes.Load(); got != 2 {
		t.Fatalf("closes after the fresh runtime's last release = %d, want 2", got)
	}
}

func TestReloadEvictsTheProjectRuntime(t *testing.T) {
	p, err := NewProjects(ProjectsConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	dir := t.TempDir()
	if _, err := p.Add(dir, ""); err != nil {
		t.Fatal(err)
	}
	root := config.ProjectDir(dir)
	projectRuntimes.Lock()
	projectRuntimes.items[root] = &ProjectRuntime{Root: root, refs: 1}
	projectRuntimes.Unlock()
	t.Cleanup(func() { evictProjectRuntime(root) })

	if _, err := p.Reload("PRJ-1"); err != nil {
		t.Fatal(err)
	}
	projectRuntimes.Lock()
	defer projectRuntimes.Unlock()
	if projectRuntimes.items[root] != nil {
		t.Error("Reload left the cached runtime for the next load to reuse")
	}
}
