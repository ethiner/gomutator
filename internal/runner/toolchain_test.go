package runner

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// TestMutantEnvMemory checks that only a launch that confirms one that exceeded its limit of hits gets a memory
// limit, and that the limit of the user comes first, whatever it is.
func TestMutantEnvMemory(t *testing.T) {
	for _, tt := range []struct {
		name  string
		user  string
		set   bool
		limit bool
		want  []string
	}{
		{"unset", "", false, true, []string{"GOMEMLIMIT=512MiB"}},
		{"another launch", "", false, false, nil},
		{"set", "2GiB", true, true, []string{"GOMEMLIMIT=2GiB"}},
		{"off", "off", true, true, []string{"GOMEMLIMIT=off"}},
		{"empty", "", true, true, []string{"GOMEMLIMIT="}},
		{"set, another launch", "2GiB", true, false, []string{"GOMEMLIMIT=2GiB"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envMemLimit, tt.user) // also restores the value of the environment of the test
			if !tt.set {
				if err := os.Unsetenv(envMemLimit); err != nil {
					t.Fatal(err)
				}
			}
			env := mutantEnv(mutantRun{mutant: instrument.Mutant{ID: 3}, limitMemory: tt.limit})
			if !slices.Contains(env, instrument.EnvActive+"=3") {
				t.Errorf("%s is not 3", instrument.EnvActive)
			}
			got := slices.DeleteFunc(env, func(kv string) bool { return !strings.HasPrefix(kv, envMemLimit+"=") })
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
