package testkit

import "os"

// HelperArgv is the real test binary invocation for a helper mode. This package
// supplies only fixtures; the process under test owns its Job/group lifetime.
func HelperArgv(mode string) []string {
	return []string{os.Args[0], "-test.run=^TestHelperProcess$", "--", mode}
}

// HelperEnv adds explicit helper settings to an environment copied from env.
func HelperEnv(env []string, overrides ...string) []string {
	out := append([]string{}, env...)
	return append(out, append([]string{"COAGENTS_TEST_HELPER=1"}, overrides...)...)
}
