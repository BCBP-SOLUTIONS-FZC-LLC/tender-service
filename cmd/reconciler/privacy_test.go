package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivacyJobsOpenTheirRolesPool(t *testing.T) {
	cases := []struct {
		job  string
		pool string
	}{
		{job: "erasure", pool: "purge"},
		{job: "subject_access", pool: "loop"},
	}
	for _, c := range cases {
		t.Run(c.job, func(t *testing.T) {
			job := jobs[c.job]
			require.NotNil(t, job.Run, "the job is built")
			assert.Equal(t, 2, job.Phase)
			cfg := unreachableSecrets(t)
			file := string(cfg.Database.LoopURLFile)
			if c.pool == "purge" {
				file = string(cfg.Database.PurgeURLFile)
			}

			n, err := job.Run(context.Background(), cfg, nil, nopLog{})

			require.Error(t, err, "a job whose database secret cannot be read fails and does not run")
			assert.Zero(t, n)
			assert.ErrorContains(t, err, c.pool+" pool: read secret file "+file, "the job runs under the role of §15.2")
		})
	}
}
