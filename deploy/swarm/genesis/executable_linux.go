package genesis

import "os"

// openExecutable opens the image that this process runs, even if its path now
// names another file.
func openExecutable() (*os.File, error) { return os.Open("/proc/self/exe") }
