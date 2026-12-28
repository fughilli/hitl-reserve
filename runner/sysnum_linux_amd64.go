package runner

// Syscall numbers the frozen syscall package lacks (linux/amd64).
const (
	sysBPF        = 321
	sysOpenat2    = 437
	sysSymlinkat  = 266
	sysReadlinkat = 267
	sysRenameat2  = 316
	sysFstatat    = 262 // newfstatat
)
