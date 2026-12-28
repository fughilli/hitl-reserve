package runner

// Syscall numbers the frozen syscall package lacks (linux/arm64).
const (
	sysBPF        = 280
	sysOpenat2    = 437
	sysSymlinkat  = 36
	sysReadlinkat = 78
	sysRenameat2  = 276
	sysFstatat    = 79
)
