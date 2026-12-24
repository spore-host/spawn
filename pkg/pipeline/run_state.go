package pipeline

import "time"

// RunInfo is what `spawn pipeline launch` knows of a new run that the
// pipeline's definition does not say.
type RunInfo struct {
	RunID           string    // NewRunID
	UserID          string    // the launching account
	ConfigKey       string    // s3://bucket/key the run's definition was uploaded to
	InstanceProfile string    // the stages' instance profile
	CreatedAt       time.Time // anchors the pipeline's deadline
}

// NewRunState is the record `spawn pipeline launch` writes for a new run of p:
// INITIALIZING, with no stages yet (the orchestrator adds them at setup), and
// every setting of p that the orchestrator reads from the record rather than
// from the definition.
//
// notification_email is one of those. Launch used to build this record field
// by field and left it out, so the orchestrator, which reads the address only
// from the record, never subscribed or published anything, and no pipeline
// ever sent a notification (#1733). TestNewRunStateCopiesEveryNamesakeSetting
// holds every definition field with a namesake in PipelineState to being
// copied here.
func NewRunState(p *Pipeline, r RunInfo) *PipelineState {
	return &PipelineState{
		PipelineID:   p.PipelineID,
		PipelineName: p.PipelineName,
		RunID:        r.RunID,
		UserID:       r.UserID,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.CreatedAt,
		Status:       StatusInitializing,
		S3ConfigKey:  r.ConfigKey,
		S3Bucket:     p.S3Bucket,
		S3Prefix:     p.S3Prefix,
		// Recorded though deprecated, so collect can say the results are
		// not there (#989).
		ResultS3Bucket:    p.ResultS3Bucket,
		ResultS3Prefix:    p.ResultS3Prefix,
		OnFailure:         p.OnFailure,
		MaxCostUSD:        p.MaxCostUSD,
		NotificationEmail: p.NotificationEmail,
		InstanceProfile:   r.InstanceProfile,
		TotalStages:       len(p.Stages),
		Stages:            []StageState{}, // empty (non-nil), as launch always wrote
	}
}
