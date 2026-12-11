package component

import (
	"reflect"
	"testing"
	"time"
)

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := map[string]struct {
		env     map[string]string
		names   []string
		check   func(Config) bool
		wantErr bool
	}{
		"defaults are the host stressors": {names: HostChecks()},
		"sizes and budget": {
			env:   map[string]string{EnvMemoryBytes: "1048576", EnvStorageBytes: "2097152", EnvTimeBudget: "30s", EnvScratchDir: "/scratch"},
			names: HostChecks(),
			check: func(c Config) bool {
				return c.MemoryBytes == 1<<20 && c.StorageBytes == 2<<20 && c.TimeBudget == 30*time.Second && c.ScratchDir == "/scratch"
			},
		},
		"groups and names, no duplicates": {
			env:   map[string]string{EnvChecks: "host, gpu_tensor_core,cpu_compute"},
			names: append(HostChecks(), CheckGPUTensorCore),
		},
		"all":             {env: map[string]string{EnvChecks: "all"}, names: append(HostChecks(), GPUChecks()...)},
		"bad bytes":       {env: map[string]string{EnvMemoryBytes: "256M"}, wantErr: true},
		"zero bytes":      {env: map[string]string{EnvStorageBytes: "0"}, wantErr: true},
		"bad duration":    {env: map[string]string{EnvTimeBudget: "soon"}, wantErr: true},
		"negative budget": {env: map[string]string{EnvTimeBudget: "-1s"}, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, names, err := FromEnv(env(tc.env))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if !reflect.DeepEqual(names, tc.names) {
				t.Errorf("names = %v, want %v", names, tc.names)
			}
			if tc.check != nil && !tc.check(c) {
				t.Errorf("config = %+v", c)
			}
		})
	}
}
