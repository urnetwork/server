package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/ur"
)

//go:wasmexport ur_start
func urStart() { ur.StandinStart(count) }

func main() {}

func came(err error) string {
	switch {
	case err == nil:
		return "yes"
	case errors.Is(err, ur.ErrRefused):
		return "refused"
	}
	return "no"
}

// Counts the orders beside it, and tries the internet and the computer's own files.
func count() {
	orders, _, err := ur.ReadFile("orders.txt")
	if err != nil {
		fmt.Println("no orders:", err)
		return
	}
	counts, version, err := ur.ReadFile("count.txt")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Println("no counts:", err)
		return
	}
	counts = fmt.Appendf(counts, "%d lanterns\n", strings.Count(string(orders), "lanterns"))
	_, err = ur.WriteFile("count.txt", counts, version)
	fmt.Println("kept:", came(err))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = ur.DialContext(ctx, "tcp", "203.0.113.72:80")
	fmt.Println("dialled:", came(err))
	_, err = os.ReadFile("/etc/passwd")
	fmt.Println("read the computer:", came(err))
	fmt.Println("SAID")
}
