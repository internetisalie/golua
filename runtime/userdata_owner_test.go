//go:build !noquotas

package runtime_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"testing"

	rt "github.com/internetisalie/golua/runtime"
)

type ownedResource struct {
	name   string
	events *[]string
}

func (res *ownedResource) ReleaseResources(*rt.UserData) {
	*res.events = append(*res.events, "release "+res.name)
}

func TestUserDataReleaseOwner(t *testing.T) {
	for _, mode := range []string{"success", "cancel", "panic", "unchanged", "remove"} {
		t.Run(mode, func(t *testing.T) {
			r := rt.New(io.Discard)
			var events []string
			original := r.NewTable()
			v := r.NewUserDataValue(&ownedResource{"parent", &events}, original)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				_, err = r.MainThread().CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
					switch mode {
					case "unchanged":
						r.SetRawMetatable(v, original)
					case "remove":
						r.SetRawMetatable(v, nil)
					default:
						r.SetRawMetatable(v, r.NewTable())
					}
					switch mode {
					case "cancel":
						cancel()
					case "panic":
						panic("child")
					}
					return nil
				})
			}()
			if mode == "panic" {
				if panicked != "child" {
					t.Fatalf("expected child panic, got %v", panicked)
				}
			} else if panicked != nil || !errors.Is(err, ctx.Err()) {
				t.Fatalf("panic = %v, error = %v, want %v", panicked, err, ctx.Err())
			}
			if len(events) != 0 {
				t.Errorf("child released parent resource: %v", events)
			}
			r.Close(nil)
			runtime.KeepAlive(v)
			if !slices.Equal(events, []string{"release parent"}) {
				t.Fatalf("after parent teardown: %v", events)
			}
		})
	}
}

func TestUserDataNestedReleaseOwners(t *testing.T) {
	r := rt.New(io.Discard)
	var events []string
	root := r.NewUserDataValue(&ownedResource{"root", &events}, nil)
	var outer, inner rt.Value
	th := r.MainThread()
	_, err := th.CallWithContext(t.Context(), rt.RuntimeContextDef{}, func() error {
		outer = r.NewUserDataValue(&ownedResource{"outer", &events}, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := th.CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
			inner = r.NewUserDataValue(&ownedResource{"inner", &events}, nil)
			for _, v := range []rt.Value{root, outer, inner} {
				r.SetRawMetatable(v, r.NewTable())
			}
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) || !slices.Equal(events, []string{"release inner"}) {
			t.Fatalf("after inner cancellation: %v, %v", events, err)
		}
		// An escaped value must not acquire a second owner after its
		// original pool has already been drained.
		r.SetRawMetatable(inner, nil)
		r.SetRawMetatable(root, r.NewTable())
		return nil
	})
	if err != nil || !slices.Equal(events, []string{"release inner", "release outer"}) {
		t.Fatalf("after outer teardown: %v, %v", events, err)
	}
	r.SetRawMetatable(outer, r.NewTable())
	r.Close(nil)
	runtime.KeepAlive([]rt.Value{root, outer, inner})
	if !slices.Equal(events, []string{"release inner", "release outer", "release root"}) {
		t.Fatalf("after root teardown: %v", events)
	}
}

func TestUserDataOwnerAndIsolatedFinalizers(t *testing.T) {
	for _, mode := range []string{"success", "cancel", "remove"} {
		t.Run(mode, func(t *testing.T) {
			r := rt.New(io.Discard)
			var events []string
			addGC := func(meta *rt.Table, name string) {
				r.SetEnvGoFunc(meta, "__gc", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					events = append(events, "gc "+name)
					return c.Next(), nil
				}, 1, false)
			}
			original := r.NewTable()
			v := r.NewUserDataValue(&ownedResource{"parent", &events}, original)
			// Reassigning the same table after adding __gc must update the
			// owner's existing mark, even from a context sharing its pool.
			_, err := r.MainThread().CallContext(rt.RuntimeContextDef{}, func() error {
				addGC(original, "parent")
				r.SetRawMetatable(v, original)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err = r.MainThread().CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
				meta := r.NewTable()
				addGC(meta, "child")
				r.SetRawMetatable(v, meta)
				if mode == "cancel" {
					cancel()
				} else if mode == "remove" {
					r.SetRawMetatable(v, nil)
				}
				return nil
			})
			var want []string
			if mode == "success" {
				want = append(want, "gc child")
			}
			if !errors.Is(err, ctx.Err()) || !slices.Equal(events, want) {
				t.Fatalf("child: %v, %v; want %v, %v", events, err, want, ctx.Err())
			}
			r.Close(nil)
			runtime.KeepAlive(v)
			want = append(want, "gc parent", "release parent")
			if !slices.Equal(events, want) {
				t.Fatalf("parent: %v, want %v", events, want)
			}
		})
	}
}
