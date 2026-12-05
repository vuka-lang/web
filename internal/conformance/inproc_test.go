package conformance

import (
	"context"
	"os"
	"testing"
)

// TestInProcessHost plays the whole corpus against the in-process engine
// (the engine package) calling the reference host directly, Go call to Go
// call — the transport an embedding Go program uses.
func TestInProcessHost(t *testing.T) {
	rep, err := Run(context.Background(), corpus(t), InProcHost{}, Options{Filter: os.Getenv("VUKA_CONFORMANCE_RUN")})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.Text())
	if !rep.Passed() {
		t.Fail()
	}
}

// TestInProcessFramedHost plays the corpus against the same in-process
// engine with the host behind host protocol v0 frames on an in-memory
// pipe: the parity proof that direct calls and frames answer alike.
func TestInProcessFramedHost(t *testing.T) {
	rep, err := Run(context.Background(), corpus(t), InProcHost{Frames: true}, Options{Filter: os.Getenv("VUKA_CONFORMANCE_RUN")})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + rep.Text())
	if !rep.Passed() {
		t.Fail()
	}
}
