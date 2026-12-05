package solver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sync"
	"testing"

	"github.com/moby/buildkit/cache"
	cacheimport "github.com/moby/buildkit/cache/remotecache/v1"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/worker"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// TestCacheReexportDoesNotGrow builds a new commit of the same project over
// and over. Every build imports the cache config that the previous build
// exported and exports its own, as CI does with a registry cache ref. The
// commit changes the source, but the output of the build stage stays the same,
// so the last step is always matched by content.
func TestCacheReexportDoesNotGrow(t *testing.T) {
	t.Parallel()

	const builds = 8

	run := func(t *testing.T, newLocalCache func() solver.CacheManager) {
		env := newReexportEnv()
		records := make([]int, builds)
		for i := range builds {
			b := env.build(t, newLocalCache(), fmt.Sprintf("commit %d", i), true)
			records[i] = b.records
			if i > 0 {
				require.Zero(t, b.execs["final"], "build %d: step with unchanged input content was not cached", i)
			}
		}
		t.Logf("records per build: %v", records)
		for i := 2; i < builds; i++ {
			require.LessOrEqual(t, records[i], records[1], "records per build: %v", records)
		}

		// the cache still holds every step of the build that exported it
		b := env.build(t, solver.NewInMemoryCacheManager(), fmt.Sprintf("commit %d", builds-1), false)
		require.Empty(t, b.execs)
	}

	t.Run("builder without local cache", func(t *testing.T) {
		run(t, solver.NewInMemoryCacheManager)
	})

	t.Run("builder with local cache", func(t *testing.T) {
		local := solver.NewInMemoryCacheManager()
		run(t, func() solver.CacheManager { return local })
	})
}

// TestCacheReexportKeepsContentLinks rebuilds a commit that is fully cached.
// Such a build matches every step by definition and never computes the content
// based key of the last step. The config it exports must still carry that key,
// or the next commit can not match the step anymore.
func TestCacheReexportKeepsContentLinks(t *testing.T) {
	t.Parallel()

	env := newReexportEnv()
	env.build(t, solver.NewInMemoryCacheManager(), "commit 0", true)

	b := env.build(t, solver.NewInMemoryCacheManager(), "commit 0", true)
	require.Empty(t, b.execs)

	b = env.build(t, solver.NewInMemoryCacheManager(), "commit 1", true)
	require.Zero(t, b.execs["final"])
}

// reexportEnv is a cache ref that every build imports and overwrites.
type reexportEnv struct {
	config   []byte
	provider cacheimport.DescriptorProvider
	imports  int

	mu     sync.Mutex
	values map[digest.Digest]string
}

func newReexportEnv() *reexportEnv {
	return &reexportEnv{
		provider: cacheimport.DescriptorProvider{},
		values:   map[digest.Digest]string{},
	}
}

type reexportBuild struct {
	// execs counts the steps that were executed, by name
	execs map[string]int
	// records is the number of records in the exported cache config
	records int
}

// build solves the graph below with the cache config of the previous export as
// cache source. The source differs per commit, the output of "run" does not.
//
//	base ── workdir ──┐
//	             src ─┴ copy ── run ──┐
//	base ── prep ─────────────────────┴ final
//
// copy and final key their second input by content, like a Dockerfile COPY.
func (env *reexportEnv) build(t *testing.T, local solver.CacheManager, commit string, export bool) reexportBuild {
	ctx := t.Context()

	var sources []solver.CacheManager
	if env.config != nil {
		cc := cacheimport.NewCacheChains()
		require.NoError(t, cacheimport.Parse(env.config, env.provider, cc))
		keys, results, err := cacheimport.NewCacheKeyStorage(cc, &reexportWorker{})
		require.NoError(t, err)
		env.imports++
		sources = append(sources, solver.NewCacheManager(ctx, fmt.Sprintf("import-%d", env.imports), keys, results))
	}

	b := &reexportBuilder{env: env, sources: sources, execs: map[string]int{}}
	base := b.vtx("base", "base", "base", nil)
	workdir := b.vtx("workdir", "workdir", "workdir", nil, base)
	src := b.vtx("src", "src "+commit, commit, nil)
	cp := b.vtx("copy", "copy", "tree of "+commit, []int{1}, workdir, src)
	run := b.vtx("run", "run", "out", nil, cp)
	prep := b.vtx("prep", "prep", "prep", nil, base)
	final := b.vtx("final", "final", "final", []int{1}, prep, run)

	s := solver.NewSolver(solver.SolverOpt{
		ResolveOpFunc: func(v solver.Vertex, _ solver.Builder) (solver.Op, error) {
			return v.Sys().(solver.Op), nil
		},
		DefaultCache: local,
	})
	defer s.Close()

	j, err := s.NewJob(identity.NewID())
	require.NoError(t, err)
	defer j.Discard()

	res, err := j.Build(ctx, solver.Edge{Vertex: final})
	require.NoError(t, err)
	require.Equal(t, "final", env.value(res))

	out := reexportBuild{execs: b.execs}
	if !export {
		return out
	}

	cc := cacheimport.NewCacheChains()
	_, err = res.CacheKeys()[0].Exporter.ExportTo(ctx, cc, solver.CacheExportOpt{
		ResolveRemotes: func(_ context.Context, res solver.Result) ([]*solver.Remote, error) {
			return []*solver.Remote{env.remote(res)}, nil
		},
		Mode: solver.CacheExportModeMax,
	})
	require.NoError(t, err)

	config, provider, err := cc.Marshal(ctx)
	require.NoError(t, err)
	maps.Copy(env.provider, provider)
	env.config, err = json.Marshal(config)
	require.NoError(t, err)

	out.records = len(config.Records)
	return out
}

func (env *reexportEnv) value(res solver.Result) string {
	switch r := res.Sys().(type) {
	case *reexportResult:
		return r.value
	case *worker.WorkerRef:
		descs := r.ImmutableRef.(*reexportRef).remote.Descriptors
		env.mu.Lock()
		defer env.mu.Unlock()
		return env.values[descs[len(descs)-1].Digest]
	}
	return ""
}

func (env *reexportEnv) remote(res solver.Result) *solver.Remote {
	if r, ok := res.Sys().(*worker.WorkerRef); ok {
		return r.ImmutableRef.(*reexportRef).remote
	}
	v := env.value(res)
	dgst := digest.FromString(v)
	env.mu.Lock()
	env.values[dgst] = v
	env.mu.Unlock()
	return &solver.Remote{Descriptors: []ocispecs.Descriptor{{
		MediaType: ocispecs.MediaTypeImageLayerGzip,
		Digest:    dgst,
		Size:      int64(len(v)),
	}}}
}

type reexportBuilder struct {
	env     *reexportEnv
	sources []solver.CacheManager

	mu    sync.Mutex
	execs map[string]int
}

func (b *reexportBuilder) vtx(name, seed, value string, contentKeyed []int, inputs ...solver.Vertex) *reexportVertex {
	v := &reexportVertex{b: b, name: name, seed: seed, value: value, contentKeyed: contentKeyed}
	for _, in := range inputs {
		v.inputs = append(v.inputs, solver.Edge{Vertex: in})
	}
	return v
}

type reexportVertex struct {
	b            *reexportBuilder
	name         string
	seed         string
	value        string
	contentKeyed []int
	inputs       []solver.Edge
}

var _ solver.Op = &reexportVertex{}

func (v *reexportVertex) Digest() digest.Digest { return digest.FromString(v.seed) }
func (v *reexportVertex) Sys() any              { return v }
func (v *reexportVertex) Inputs() []solver.Edge { return v.inputs }
func (v *reexportVertex) Name() string          { return v.name }

func (v *reexportVertex) Options() solver.VertexOptions {
	return solver.VertexOptions{CacheSources: v.b.sources}
}

func (v *reexportVertex) CacheMap(context.Context, solver.JobContext, int) (*solver.CacheMap, bool, error) {
	m := &solver.CacheMap{
		Digest: digest.FromString("op " + v.seed),
		Deps: make([]struct {
			Selector          digest.Digest
			ComputeDigestFunc solver.ResultBasedCacheFunc
			PreprocessFunc    solver.PreprocessFunc
		}, len(v.inputs)),
	}
	for _, i := range v.contentKeyed {
		m.Deps[i].ComputeDigestFunc = func(_ context.Context, res solver.Result, _ session.Group) (digest.Digest, error) {
			return digest.FromString("content " + v.b.env.value(res)), nil
		}
	}
	return m, true, nil
}

func (v *reexportVertex) Exec(context.Context, solver.JobContext, []solver.Result) ([]solver.Result, error) {
	v.b.mu.Lock()
	v.b.execs[v.name]++
	v.b.mu.Unlock()
	return []solver.Result{&reexportResult{id: identity.NewID(), value: v.value}}, nil
}

func (v *reexportVertex) Acquire(context.Context) (solver.ReleaseFunc, error) {
	return func() {}, nil
}

type reexportResult struct {
	id    string
	value string
}

func (r *reexportResult) ID() string                    { return r.id }
func (r *reexportResult) Release(context.Context) error { return nil }
func (r *reexportResult) Sys() any                      { return r }
func (r *reexportResult) Clone() solver.Result          { return r }

// reexportWorker turns the results of an imported cache config back into
// build results. The embedded interfaces are nil: nothing else is called.
type reexportWorker struct {
	worker.Worker
}

func (w *reexportWorker) ID() string { return "reexport" }

func (w *reexportWorker) FromRemote(_ context.Context, remote *solver.Remote) (cache.ImmutableRef, error) {
	return &reexportRef{id: identity.NewID(), remote: remote}, nil
}

type reexportRef struct {
	cache.ImmutableRef
	id     string
	remote *solver.Remote
}

func (r *reexportRef) ID() string                    { return r.id }
func (r *reexportRef) Release(context.Context) error { return nil }
func (r *reexportRef) Clone() cache.ImmutableRef     { return r }
