package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/sageox/ox/internal/errkind"
)

// Only the hook reads this anonymous pipe. Never parse prime's stderr or
// stdout: both can contain arbitrary repository and coworker data.
const primeFailureFD = "OX_INTERNAL_PRIME_FAILURE_FD"

type primeFailure struct {
	Kind   errkind.Kind
	Detail string
}

func runPrimeChild(cmd *exec.Cmd) error {
	r, w, err := os.Pipe()
	if err != nil {
		return cmd.Run()
	}
	defer r.Close()
	if !inheritPrimePipe(cmd, w) {
		w.Close()
		return cmd.Run()
	}
	// A single bounded record (200 bytes of detail before JSON escaping)
	// fits in the pipe even though the parent waits before reading.
	err = cmd.Run()
	w.Close()
	if err == nil {
		return nil
	}
	var failure primeFailure
	if json.NewDecoder(io.LimitReader(r, 2048)).Decode(&failure) != nil || failure.Kind == "" || failure.Detail == "" || len(failure.Detail) > postHogMaxDetail {
		return err
	}
	return errkind.WithDetail(failure.Kind, failure.Detail, err)
}

// Consume the hook's descriptor before prime can launch any grandchildren.
func takePrimePipe() *os.File {
	raw := os.Getenv(primeFailureFD)
	if raw == "" {
		return nil
	}
	_ = os.Unsetenv(primeFailureFD)
	fd, err := strconv.ParseUint(raw, 10, strconv.IntSize)
	if err != nil || fd < 3 || !startedByOx || len(os.Args) != 3 || os.Args[1] != "agent" || os.Args[2] != "prime" {
		return nil
	}
	return openPrimePipe(uintptr(fd))
}

func reportPrimeFailure(w io.Writer, err error, exitCode int) {
	if exitCode == 0 {
		return
	}
	detail := postHogErrorDetail(err)
	if detail == "" {
		detail = "agent prime failed"
	}
	_ = json.NewEncoder(w).Encode(primeFailure{Kind: errkind.Kind(postHogErrorKind(err, exitCode)), Detail: detail})
}
