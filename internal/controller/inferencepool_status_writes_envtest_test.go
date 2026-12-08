/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"
)

// Design 007 §2, Part 2b: Kubernetes writes caused by InferencePool
// watch failures and recovery, counted at the manager's HTTP transport
// with the client limits production gets from ctrl.GetConfigOrDie (20
// QPS, burst 30) and one worker per controller.
//
// AIBOM_POOL_WRITES_WORKLOADS sets the number of inference workloads
// (default 40) and AIBOM_POOL_WRITES_FLAPS the number of rapid
// failure/recovery cycles (default 1: repeated cycles wait out client-go
// reflector backoff, 30-60s each); every phase logs a MEASURE line.

// writeCounter counts the write requests (POST, PUT, PATCH, DELETE) a
// client sends, by resource, response code and object, across every
// transport client-go builds from the config (see wrap).
type writeCounter struct {
	mu        sync.Mutex
	byClass   map[string]int // "PUT aiboms/status 200"
	perObject map[string]int // successful aiboms/status writes per AIBOM
	bytes     int64          // request bodies of aiboms/status writes
	last      time.Time      // last aiboms/status write
}

// wrap is a rest.Config WrapTransport: one counting round tripper per
// transport, all recording into w.
func (w *writeCounter) wrap(next http.RoundTripper) http.RoundTripper {
	return countingTransport{next: next, w: w}
}

type countingTransport struct {
	next http.RoundTripper
	w    *writeCounter
}

func (t countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	t.w.record(req, resp, err)
	return resp, err
}

func (w *writeCounter) record(req *http.Request, resp *http.Response, err error) {
	if req.Method == http.MethodGet {
		return
	}
	code := "error"
	if err == nil {
		code = strconv.Itoa(resp.StatusCode)
	}
	class, object := writeClass(req.URL.Path)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.byClass[req.Method+" "+class+" "+code]++
	if class == "aiboms/status" {
		w.bytes += req.ContentLength
		w.last = time.Now()
		if err == nil && resp.StatusCode < 300 {
			w.perObject[object]++
		}
	}
}

// writeClass returns the resource of an API path ("aiboms",
// "aiboms/status", "events", ...) and the namespace/name it names.
func writeClass(path string) (class, object string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] != "namespaces" {
			continue
		}
		ns, rest := parts[i+1], parts[i+2:]
		switch {
		case len(rest) >= 3:
			return rest[0] + "/" + rest[2], ns + "/" + rest[1]
		case len(rest) == 2:
			return rest[0], ns + "/" + rest[1]
		case len(rest) == 1:
			return rest[0], ""
		}
	}
	if len(parts) > 0 {
		return parts[len(parts)-1], ""
	}
	return path, ""
}

type writeSnapshot struct {
	byClass   map[string]int
	perObject map[string]int
	bytes     int64
	last      time.Time
}

func (w *writeCounter) snapshot() writeSnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := writeSnapshot{byClass: map[string]int{}, perObject: map[string]int{}, bytes: w.bytes, last: w.last}
	for k, v := range w.byClass {
		s.byClass[k] = v
	}
	for k, v := range w.perObject {
		s.perObject[k] = v
	}
	return s
}

// writeDelta is what happened between two snapshots.
type writeDelta struct {
	statusOK, statusConflict, statusOther int
	aibomWrites, otherWrites              int
	maxPerAIBOM                           int
	bytes                                 int64
	other                                 []string
}

func deltaOf(a, b writeSnapshot) writeDelta {
	var d writeDelta
	for k, v := range b.byClass {
		n := v - a.byClass[k]
		if n == 0 {
			continue
		}
		f := strings.Fields(k) // method class code
		switch {
		case f[1] == "aiboms/status" && strings.HasPrefix(f[2], "2"):
			d.statusOK += n
		case f[1] == "aiboms/status" && f[2] == "409":
			d.statusConflict += n
		case f[1] == "aiboms/status":
			d.statusOther += n
		case f[1] == "aiboms":
			d.aibomWrites += n
			d.other = append(d.other, fmt.Sprintf("%s=%d", k, n))
		default:
			d.otherWrites += n
			d.other = append(d.other, fmt.Sprintf("%s=%d", k, n))
		}
	}
	for k, v := range b.perObject {
		if n := v - a.perObject[k]; n > d.maxPerAIBOM {
			d.maxPerAIBOM = n
		}
	}
	d.bytes = b.bytes - a.bytes
	return d
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		t.Fatalf("%s=%q: want a positive integer", name, v)
	}
	return n
}

func TestIntegration_InferencePoolSummary_StatusWritesPerOutage(t *testing.T) {
	n := envInt(t, "AIBOM_POOL_WRITES_WORKLOADS", 40)
	flaps := envInt(t, "AIBOM_POOL_WRITES_FLAPS", 1)
	const perNamespace = 100
	timeout := 2*time.Minute + time.Duration(n)*300*time.Millisecond

	fault := &poolFault{}
	ds := &docSink{}
	counter := &writeCounter{byClass: map[string]int{}, perObject: map[string]int{}}
	env := startEnvTestWith(t, envTestOptions{
		pools: faultyPools(fault),
		// Every full build is emitted to this sink; documents stay inline.
		snapshot: func(s *config.Snapshot) { s.ExternalSinks = []sink.Sink{ds} },
		restConfig: func(c *rest.Config) {
			c.QPS, c.Burst = 20, 30 // ctrl.GetConfigOrDie defaults
			c.Wrap(counter.wrap)
		},
	})
	ctx := context.Background()
	fast := rest.CopyConfig(env.cfg)
	fast.QPS, fast.Burst = 1000, 2000
	c, err := client.New(fast, client.Options{Scheme: env.scheme})
	if err != nil {
		t.Fatal(err)
	}

	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	var namespaces []string
	for i := 0; i*perNamespace < n; i++ {
		ns := fmt.Sprintf("pool-writes-%d", i)
		namespaces = append(namespaces, ns)
		mustCreateOptedInNamespace(t, c, ctx, ns)
		createPool(t, c, ctx, ns, "p", serving, "epp")
	}
	inScope := map[string]bool{}
	for _, ns := range namespaces {
		inScope[ns] = true
	}
	for i := range n {
		ns := namespaces[i/perNamespace]
		mustCreate(t, c, ctx, poolDeployment(ns, fmt.Sprintf("vllm-%d", i), serving, nil, "vllm/vllm-openai:v0.6.3"))
	}

	// allAIBOMs waits until all n AIBOMs satisfy ok and returns them.
	allAIBOMs := func(what string, ok func(*aibomv1beta1.AIBOM) bool) map[types.NamespacedName]aibomv1beta1.AIBOM {
		t.Helper()
		var got map[types.NamespacedName]aibomv1beta1.AIBOM
		eventually(t, timeout, 500*time.Millisecond, func() error {
			var list aibomv1beta1.AIBOMList
			if err := c.List(ctx, &list); err != nil {
				return err
			}
			got = map[types.NamespacedName]aibomv1beta1.AIBOM{}
			for i := range list.Items {
				a := list.Items[i]
				if inScope[a.Namespace] && ok(&a) {
					got[client.ObjectKeyFromObject(&a)] = a
				}
			}
			if len(got) != n {
				return fmt.Errorf("%s: %d of %d AIBOMs", what, len(got), n)
			}
			return nil
		})
		return got
	}
	lookupIs := func(lookup string) func(*aibomv1beta1.AIBOM) bool {
		return func(a *aibomv1beta1.AIBOM) bool {
			s := a.Status.Summary
			return s != nil && s.InferencePoolLookup == lookup && len(s.InferencePools) == 1 && s.InferencePools[0] == "p"
		}
	}
	// quiesce waits until no AIBOM status write has happened for 3s.
	quiesce := func() writeSnapshot {
		t.Helper()
		var s writeSnapshot
		eventually(t, timeout, 500*time.Millisecond, func() error {
			s = counter.snapshot()
			if idle := time.Since(s.last); idle < 3*time.Second {
				return fmt.Errorf("last status write %s ago", idle.Round(time.Millisecond))
			}
			return nil
		})
		return s
	}
	emissions := func() int {
		total := 0
		for i := range n {
			total += len(ds.emitted(fmt.Sprintf("vllm-%d", i)))
		}
		return total
	}
	unchanged := func(phase string, before, after map[types.NamespacedName]aibomv1beta1.AIBOM) {
		t.Helper()
		for k, b := range before {
			a := after[k]
			if a.Status.InputHash != b.Status.InputHash || documentSHA(&a) != documentSHA(&b) {
				t.Fatalf("%s: %s document or input hash changed", phase, k)
			}
		}
	}
	report := func(phase string, d writeDelta, drain time.Duration, emitted int) {
		t.Logf("MEASURE phase=%s workloads=%d statusWrites=%d conflicts=%d otherStatusResponses=%d maxPerAIBOM=%d statusBytes=%d aibomObjectWrites=%d otherWrites=%d emissions=%d drain=%s other=%v",
			phase, n, d.statusOK, d.statusConflict, d.statusOther, d.maxPerAIBOM, d.bytes, d.aibomWrites, d.otherWrites, emitted, drain.Round(100*time.Millisecond), d.other)
	}

	start := time.Now()
	initial := allAIBOMs("initial known", lookupIs(aibomv1beta1.InferencePoolLookupKnown))
	s0 := quiesce()
	e0 := emissions()
	if e0 != n {
		t.Fatalf("initial emissions %d, want %d", e0, n)
	}
	t.Logf("MEASURE phase=setup workloads=%d namespaces=%d ready=%s statusWrites=%d", n, len(namespaces),
		s0.last.Sub(start).Round(100*time.Millisecond), deltaOf(writeSnapshot{}, s0).statusOK)

	// One outage: list/watch fail; every inference workload records
	// "unavailable" once, status only.
	t0 := time.Now()
	fault.set(true)
	fault.breakWatches()
	waitViewState(t, env, PoolViewUnsynced)
	during := allAIBOMs("outage unavailable", lookupIs(aibomv1beta1.InferencePoolLookupUnavailable))
	s1 := quiesce()
	d := deltaOf(s0, s1)
	report("outage", d, s1.last.Sub(t0), emissions()-e0)
	unchanged("outage", initial, during)
	if d.statusOK != n || d.maxPerAIBOM != 1 || d.aibomWrites != 0 || emissions() != e0 {
		t.Fatalf("outage: %d status writes (max %d per AIBOM), %d AIBOM object writes, %d emissions; want %d, 1, 0, 0",
			d.statusOK, d.maxPerAIBOM, d.aibomWrites, emissions()-e0, n)
	}

	// Recovery: back to "known", once each.
	t1 := time.Now()
	fault.set(false)
	waitViewState(t, env, PoolViewUsable)
	after := allAIBOMs("recovered known", lookupIs(aibomv1beta1.InferencePoolLookupKnown))
	s2 := quiesce()
	d = deltaOf(s1, s2)
	report("recovery", d, s2.last.Sub(t1), emissions()-e0)
	unchanged("recovery", initial, after)
	if d.statusOK != n || d.maxPerAIBOM != 1 || d.aibomWrites != 0 || emissions() != e0 {
		t.Fatalf("recovery: %d status writes (max %d per AIBOM), %d AIBOM object writes, %d emissions; want %d, 1, 0, 0",
			d.statusOK, d.maxPerAIBOM, d.aibomWrites, emissions()-e0, n)
	}

	// Flapping: rapid failure/recovery cycles, without waiting for the
	// re-enqueued workloads to drain in between.
	t2 := time.Now()
	var cycles []string
	for i := range flaps {
		c0 := time.Now()
		fault.set(true)
		fault.breakWatches()
		waitViewState(t, env, PoolViewUnsynced)
		fault.set(false)
		waitViewState(t, env, PoolViewUsable)
		cycles = append(cycles, fmt.Sprintf("%d:%s", i+1, time.Since(c0).Round(100*time.Millisecond)))
	}
	final := allAIBOMs("after flapping known", lookupIs(aibomv1beta1.InferencePoolLookupKnown))
	s3 := quiesce()
	d = deltaOf(s2, s3)
	report(fmt.Sprintf("flapping(cycles=%d)", flaps), d, s3.last.Sub(t2), emissions()-e0)
	t.Logf("MEASURE flapping cycle durations (fault to view usable): %v", cycles)
	unchanged("flapping", initial, final)
	if d.statusOK > 2*n*flaps || d.maxPerAIBOM > 2*flaps || d.aibomWrites != 0 || emissions() != e0 {
		t.Fatalf("flapping: %d status writes (max %d per AIBOM), %d AIBOM object writes, %d emissions; want <= %d, <= %d, 0, 0",
			d.statusOK, d.maxPerAIBOM, d.aibomWrites, emissions()-e0, 2*n*flaps, 2*flaps)
	}
	requireManagerRunning(t, env)
}
