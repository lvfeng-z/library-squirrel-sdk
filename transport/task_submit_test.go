package transport

import (
	"context"
	"fmt"
	"github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/lvfeng-z/library-squirrel-sdk/gen"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func submitConn(t *testing.T, s *grpc.Server) *grpc.ClientConn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ln)
	t.Cleanup(s.Stop)
	c, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestSubmitIdleAndDisable(t *testing.T) {
	const idle = 250 * time.Millisecond
	var disabled atomic.Bool
	s := grpc.NewServer()
	srv := NewHostServiceServer(HostDeps{ResolveSubmit: func(string) (dto.SubmitConsumer, func() bool) {
		return func(_ context.Context, ch <-chan *dto.CreateStreamItem, end *dto.SubmitOutcome) *dto.SubmitReceipt {
			for range ch {
			}
			time.Sleep(2 * idle)
			return &dto.SubmitReceipt{State: dto.SubmitFailed, Detail: end.Failure}
		}, func() bool { return !disabled.Load() }
	}})
	srv.submitIdle = idle
	gen.RegisterHostServiceServer(s, srv)
	host := gen.NewHostServiceClient(submitConn(t, s))
	for _, stop := range []bool{false, true} {
		stream, e := host.SubmitTasks(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		send := func(f *gen.SubmitFrame) {
			if err := stream.Send(f); err != nil {
				t.Fatal(err)
			}
		}
		send(&gen.SubmitFrame{Body: &gen.SubmitFrame_ExtensionId{ExtensionId: "ext"}})
		for _, start := range []bool{true, false} {
			for i := 0; i < 5; i++ {
				time.Sleep(idle / 4)
				send(&gen.SubmitFrame{Body: &gen.SubmitFrame_Heartbeat{Heartbeat: &gen.Heartbeat{}}})
			}
			if start {
				send(&gen.SubmitFrame{ItemId: "A", Body: &gen.SubmitFrame_Task{Task: &gen.TaskCreateResponse{}}})
			}
		}
		reason := "空闲超时"
		if stop {
			disabled.Store(true)
			reason = "停用"
			send(&gen.SubmitFrame{Body: &gen.SubmitFrame_Heartbeat{Heartbeat: &gen.Heartbeat{}}})
		}
		time.Sleep(2 * idle)
		r, err := stream.CloseAndRecv()
		if err != nil || !strings.Contains(r.Detail, reason) {
			t.Fatal(r, err)
		}
	}
}

func TestSubmitTasksWire(t *testing.T) {

	s := grpc.NewServer()
	RegisterHostService(s, HostDeps{ResolveSubmit: func(id string) (dto.SubmitConsumer, func() bool) {
		return func(_ context.Context, in <-chan *dto.CreateStreamItem, o *dto.SubmitOutcome) *dto.SubmitReceipt {
			for range in {
			}
			r := &dto.SubmitReceipt{State: dto.SubmitComplete, Detail: o.Failure}
			if o.Failure != "" {
				r.State = dto.SubmitFailed
			}
			for _, key := range o.IDs {
				r.Items = append(r.Items, &dto.SubmitItemResult{ItemId: key, State: dto.SubmitComplete})
			}
			return r
		}, func() bool { return id == "valid" }
	}})
	conn := submitConn(t, s)
	c := NewPluginContextClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, n := range []int{dto.MaxSubmitItems, dto.MaxSubmitItems + 1} {
		r, e := c.SubmitTasks(ctx, "valid", func(_ context.Context, emit func(string, *dto.CreateStreamItem) error) error {
			for i := 0; i < n; i++ {
				if err := emit(fmt.Sprintf("%0128d", i), dto.TaskItem(&dto.TaskCreateResponse{TaskName: "leaf"})); err != nil {
					return err
				}
			}
			return nil
		})
		if e != nil || len(r.Items) != dto.MaxSubmitItems || (n == dto.MaxSubmitItems) != (r.State == dto.SubmitComplete) {
			t.Fatal(e, r.State, len(r.Items))
		}
	}
	for _, id := range []string{"disabled", "valid"} {
		r, e := c.SubmitTasks(ctx, id, func(_ context.Context, emit func(string, *dto.CreateStreamItem) error) error {
			return emit(strings.Repeat("x", 129), dto.TaskItem(&dto.TaskCreateResponse{}))
		})
		if e != nil || r.State == dto.SubmitComplete || len(r.Items) != 0 {
			t.Fatal(r, e)
		}
	}
	st, err := gen.NewHostServiceClient(conn).SubmitTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, frame := range []*gen.SubmitFrame{{Body: &gen.SubmitFrame_ExtensionId{ExtensionId: "valid"}}, {Body: &gen.SubmitFrame_Heartbeat{Heartbeat: &gen.Heartbeat{}}}, {Body: &gen.SubmitFrame_End{End: gen.SubmitEnd_COMPLETE}}, {Body: &gen.SubmitFrame_End{End: gen.SubmitEnd_COMPLETE}}} {
		if e := st.Send(frame); e != nil {
			t.Fatal(e)
		}
	}
	if r, e := st.CloseAndRecv(); e != nil || r.State != dto.SubmitFailed {
		t.Fatal(r, e)
	}
	cut, stop := context.WithCancel(ctx)
	_, e := c.SubmitTasks(cut, "valid", func(ctx context.Context, emit func(string, *dto.CreateStreamItem) error) error {
		stop()
		<-ctx.Done()
		return ctx.Err()
	})
	if e == nil {
		t.Fatal("调用取消后仍成功")
	}
}
