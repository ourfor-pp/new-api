package service

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

type statsRollupHandler struct{}

func init() {
	RegisterSystemTaskHandler(statsRollupHandler{})
}

func (statsRollupHandler) Type() string            { return "stats_rollup" }
func (statsRollupHandler) Interval() time.Duration { return time.Minute }
func (statsRollupHandler) NewPayload() any         { return nil }

func (statsRollupHandler) Enabled() bool {
	return model.StatsRollupEnabled() && common.GetEnvOrDefaultBool("STATS_ROLLUP_WORKER", true) &&
		common.CheckSystemOverload(common.GetSystemStatus(), common.GetPerformanceMonitorConfig(), time.Now()) == nil
}

func (h statsRollupHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	var hours int
	if h.Enabled() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var err error
		hours, err = model.RunStatsRollupBatch(ctx)
		if err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, map[string]int{"hours": hours}, ""); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}
