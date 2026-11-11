package native

import "fmt"

func fmtSprintf(f string, a ...any) string { return fmt.Sprintf(f, a...) }
