package reconciler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/containerd/errdefs"
	"github.com/gofiber/fiber/v3"
	"github.com/mevlutkural/moduleos/apps/control-plane/internal/api/handler"
	"github.com/mevlutkural/moduleos/apps/control-plane/internal/app"
	"github.com/mevlutkural/moduleos/apps/control-plane/internal/store"
	"github.com/mevlutkural/moduleos/apps/control-plane/internal/swarm"
	"github.com/valyala/fasthttp"
)

func TestScaleQueueSurvivesRequestPathReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, service, st, runtime := newInternalReconciler(t)
		created := mustCreateInternalApp(t, service, app.CreateAppRequest{Name: "genesis-test-p3a0", Image: "nginx:1.27"})
		if err := r.ReconcileApplication(t.Context(), created.Name); err != nil {
			t.Fatal(err)
		}
		service.WithReconcileQueue(r)

		appHandler, err := handler.NewApplicationHandler(service, r.log)
		if err != nil {
			t.Fatal(err)
		}
		server := fiber.New(fiber.Config{CaseSensitive: true, StrictRouting: true})
		const prefix = "/api/v1/apps/"
		path := prefix + created.Name + "/scale"
		server.Post(prefix+":name/scale", func(c fiber.Ctx) error {
			if err := appHandler.Scale(c); err != nil {
				return err
			}
			if status := c.Response().StatusCode(); status != http.StatusAccepted {
				t.Fatalf("scale status = %d, want 202", status)
			}

			// Reuse the same Fiber path buffer before the worker reads the queue.
			// Pick an overwrite that misses the old pending slot even if some
			// replacement names happen to share its randomized map hash tag.
			for first := 'a'; first <= 'z'; first++ {
				replacement := string(first) + created.Name[1:]
				if replacement == created.Name {
					continue
				}
				c.Path(prefix + replacement + "/scale")
				if _, matches := r.pending[replacement]; !matches {
					break
				}
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.worker(ctx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			checkScaled := func(source string) {
				t.Helper()
				current, err := st.GetApplication(ctx, created.Name)
				if err != nil {
					t.Fatal(err)
				}
				if current.DesiredGeneration != 2 || current.ObservedGeneration != 2 || current.ObservedState != store.ObservedStateRunning {
					t.Errorf("%s left scale at desired=%d observed=%d state=%s", source, current.DesiredGeneration, current.ObservedGeneration, current.ObservedState)
				}
			}

			synctest.Wait()
			checkScaled("API queue")

			// A later request for the original app can restore the spelling in
			// the borrowed buffer, making the stale pending slot match again.
			c.Path(path)
			r.Enqueue(created.Name)
			r.enqueueFullScan(ctx)
			synctest.Wait()
			checkScaled("event enqueue and full scan")

			if _, err := service.DeleteAppIntentIfMatch(ctx, created.Name, created.ID, 2); err != nil {
				t.Fatal(err)
			}
			r.enqueueFullScan(ctx)
			synctest.Wait()
			current, err := st.GetApplication(ctx, created.Name)
			if err == nil {
				t.Errorf("full scan left delete at desired=%d observed=%d state=%s", current.DesiredGeneration, current.ObservedGeneration, current.ObservedState)
			} else if !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			if _, err := runtime.InspectService(ctx, swarm.ServiceName(created.Name)); !errdefs.IsNotFound(err) {
				t.Errorf("fake Swarm service still present or inspection failed: %v", err)
			}
			return nil
		})

		var request fasthttp.Request
		request.Header.SetMethod(http.MethodPost)
		request.Header.SetContentType("application/json")
		request.Header.Set("If-Match", strings.Join([]string{`"app`, created.ID, `1"`}, ":"))
		request.SetRequestURI(path)
		request.SetBodyString(`{"replicas":2}`)
		var ctx fasthttp.RequestCtx
		ctx.Init(&request, nil, nil)
		server.Handler()(&ctx)
	})
}
