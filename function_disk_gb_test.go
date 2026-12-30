package mosaic

import (
	"context"
	"testing"
)

func TestChangingTheCallersDiskGBDoesNotChangeTheSpecification(t *testing.T) {
	client, calls := runRecorder(t)
	disk := 40
	function := client.Function(Command{Cmd: "true"}, FunctionOptions{
		DiskGB: &disk,
	})

	disk = 80

	if _, err := function.Invoke(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := function.InvokeWith(context.Background(), InvocationOverrides{
		Cwd: str("/workspace"),
		Env: map[string]string{"KEY": "value"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := function.Invoke(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(*calls) != 3 {
		t.Fatalf("invocations made %d requests, want 3", len(*calls))
	}
	for i, call := range *calls {
		if call.body["disk_gb"] != float64(40) {
			t.Fatalf("call %d disk_gb = %#v, want 40", i, call.body["disk_gb"])
		}
	}
}

func TestCloneRunOnceOptionsDeepCopiesDiskGB(t *testing.T) {
	disk := 40
	source := RunOnceOptions{
		CreateOptions: CreateOptions{
			DiskGB: &disk,
		},
	}

	first := cloneRunOnceOptions(source)
	second := cloneRunOnceOptions(source)

	if first.DiskGB == nil || second.DiskGB == nil {
		t.Fatalf("cloned DiskGB is nil: first=%v second=%v", first.DiskGB, second.DiskGB)
	}
	if first.DiskGB == source.DiskGB || second.DiskGB == source.DiskGB || first.DiskGB == second.DiskGB {
		t.Fatalf("DiskGB pointers were aliased: source=%p first=%p second=%p", source.DiskGB, first.DiskGB, second.DiskGB)
	}
	if *first.DiskGB != 40 || *second.DiskGB != 40 {
		t.Fatalf("cloned DiskGB values = %d, %d; want 40, 40", *first.DiskGB, *second.DiskGB)
	}

	*first.DiskGB = 90
	if *source.DiskGB != 40 || *second.DiskGB != 40 || disk != 40 {
		t.Fatalf("mutating one clone affected others: disk=%d source=%d second=%d", disk, *source.DiskGB, *second.DiskGB)
	}

	empty := cloneRunOnceOptions(RunOnceOptions{})
	if empty.DiskGB != nil {
		t.Fatalf("nil DiskGB became non-nil: %v", *empty.DiskGB)
	}
}

func TestFunctionOmitsDiskGBWhenNil(t *testing.T) {
	client, calls := runRecorder(t)
	function := client.Function(Command{Cmd: "true"}, FunctionOptions{})

	if _, err := function.Invoke(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := function.InvokeWith(context.Background(), InvocationOverrides{
		Cwd: str("/workspace"),
	}); err != nil {
		t.Fatal(err)
	}

	if len(*calls) != 2 {
		t.Fatalf("invocations made %d requests, want 2", len(*calls))
	}
	for i, call := range *calls {
		if value, present := call.body["disk_gb"]; present {
			t.Fatalf("call %d unexpectedly sent disk_gb = %#v", i, value)
		}
	}
}
