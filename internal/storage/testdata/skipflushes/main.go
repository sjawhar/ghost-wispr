// Command skipflushes calls storage.SkipFlushesForTests from an ordinary
// program, which no program may do: TestSkipFlushesRefusesOutsideATestBinary
// builds it and wants the call to panic before the program prints anything.
package main

import (
	"fmt"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func main() {
	storage.SkipFlushesForTests()
	fmt.Println("flushes skipped outside a test binary")
}
