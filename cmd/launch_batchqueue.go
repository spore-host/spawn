package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spore-host/spawn/pkg/audit"
	"github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/platform"
	"github.com/spore-host/spawn/pkg/queue"
	"github.com/spore-host/spawn/pkg/staging"
	"github.com/spore-host/spawn/pkg/userdata"
)

// launchWithBatchQueue launches a single instance with a batch job queue
func launchWithBatchQueue(ctx context.Context, plat *platform.Platform, auditLog *audit.AuditLogger) error {
	fmt.Fprintf(os.Stderr, "\n📦 Launching Batch Queue Instance\n\n")

	// Load and validate queue configuration
	var queueConfig *queue.QueueConfig
	var err error

	if queueTemplate != "" {
		// Generate from template
		fmt.Fprintf(os.Stderr, "📋 Loading template: %s\n", queueTemplate)
		tmpl, err := queue.LoadTemplate(queueTemplate)
		if err != nil {
			return fmt.Errorf("failed to load template: %w", err)
		}

		// Show required variables if none provided
		if len(templateVars) == 0 {
			var requiredVars []string
			for _, v := range tmpl.Variables {
				if v.Required {
					requiredVars = append(requiredVars, v.Name)
				}
			}
			if len(requiredVars) > 0 {
				return fmt.Errorf("template requires variables: %v\nUse --template-var KEY=VALUE", requiredVars)
			}
		}

		fmt.Fprintf(os.Stderr, "✓ Template loaded: %s (%d jobs)\n", tmpl.Description, len(tmpl.Config.Jobs))
		fmt.Fprintf(os.Stderr, "🔧 Substituting variables...\n")

		queueConfig, err = tmpl.Substitute(templateVars)
		if err != nil {
			return fmt.Errorf("failed to generate queue from template: %w", err)
		}

		fmt.Fprintf(os.Stderr, "✓ Queue generated: %d jobs\n", len(queueConfig.Jobs))
	} else if batchQueueFile != "" {
		// Load from file
		fmt.Fprintf(os.Stderr, "📋 Loading queue configuration...\n")
		// LoadUserConfig, not LoadConfig: a hand-written queue file may omit
		// queue_id and get a generated one (#1131).
		queueConfig, err = queue.LoadUserConfig(batchQueueFile)
		if err != nil {
			return fmt.Errorf("failed to load queue configuration: %w", err)
		}
		fmt.Fprintf(os.Stderr, "✓ Queue loaded: %d jobs\n", len(queueConfig.Jobs))
	} else {
		return fmt.Errorf("either --batch-queue or --queue-template is required")
	}

	// Validate required flags
	if instanceType == "" {
		return fmt.Errorf("--instance-type is required for batch queue mode")
	}
	if err := validateBatchQueueResults(queueConfig.ResultS3Bucket, queueConfig.ResultS3Prefix); err != nil {
		return err
	}

	// The instance's config, with --tag and --team (#1356). Its region, AMI and
	// user data are filled in below. Built here so a tag set over AWS's 50-tag
	// limit is refused before the region lookup, the queue upload, the key pair
	// and the IAM role (#1336).
	launchConfig, err := batchQueueLaunchConfig(ctx, queueConfig)
	if err != nil {
		return err
	}
	if err := preflightLaunchTags(launchConfig); err != nil {
		return err
	}

	// Auto-detect region if not specified
	queueRegion := region
	if queueRegion == "" {
		resolved, why, rerr := resolveLaunchRegion(ctx, "", instanceType)
		if rerr != nil {
			return fmt.Errorf("could not choose a region for %s: %w\n"+
				"Pass --region, or set AWS_REGION / a default in your spore config",
				instanceType, rerr)
		}
		fmt.Fprintf(os.Stderr, "🌍 Region: %s (%s)\n", resolved, why)
		queueRegion = resolved
	}

	// The compute account, where the queue instance runs: the caller's own
	// unless SPAWN_COMPUTE_PROFILE / compute_profile names another (#1538).
	devCfg, err := spawnconfig.LoadComputeAWSConfig(ctx, queueRegion)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get AWS account ID
	accountID, err := aws.NewClientFromConfig(devCfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get caller identity: %w", err)
	}

	// Auto-detect AMI if not specified. A read, so it is done before
	// anything is created: the VPC Block Public Access check below counts
	// the image's aws CLI download.
	resolvedAMI := ami
	if resolvedAMI == "" {
		awsClientForAMI, amiErr := aws.NewClientWithRegion(ctx, queueRegion)
		if amiErr == nil {
			if detected, amiErr2 := awsClientForAMI.GetRecommendedAMI(ctx, queueRegion, instanceType); amiErr2 == nil {
				resolvedAMI = detected
			}
		}
	}
	launchConfig.Region, launchConfig.AMI = queueRegion, resolvedAMI

	// Initialize AWS client pinned to the resolved queue region (#276).
	awsClient, err := aws.NewClientWithRegion(ctx, queueRegion)
	if err != nil {
		return fmt.Errorf("failed to initialize AWS client: %w", err)
	}

	// VPC Block Public Access (#1691), before the queue upload, the key pair
	// and the role, none of which Launch's own check would undo.
	if err := preflightBlockPublicAccess(ctx, awsClient, launchConfig, nil, os.Stderr); err != nil {
		return err
	}

	// Upload queue configuration to S3
	fmt.Fprintf(os.Stderr, "\n📤 Uploading queue configuration to S3...\n")

	// Create queue JSON
	queueJSON, err := json.MarshalIndent(queueConfig, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal queue config: %w", err)
	}

	// Write to temp file
	tmpFile, err := os.CreateTemp("", "spawn-queue-*.json")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() { _ = os.Remove(tmpFile.Name()) }()

	if _, err := tmpFile.Write(queueJSON); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write temp file: %w", err)
	}
	_ = tmpFile.Close()

	// Upload to S3
	stagingClient := staging.NewClient(devCfg, accountID)
	scheduleBucket, s3Key, size, _, err := stagingClient.UploadQueueConfig(ctx, tmpFile.Name(), queueConfig.QueueID, queueRegion)
	if err != nil {
		return fmt.Errorf("failed to upload queue config: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ Uploaded: %s (%.2f KB)\n", s3Key, float64(size)/1024)

	// Build combined user-data: standard spored installer + queue runner.
	// The queue runner script waits for spored to be ready before executing jobs.
	s3URL := fmt.Sprintf("s3://%s/%s", scheduleBucket, s3Key)
	queueRunnerScript := userdata.GenerateQueueRunnerUserData(s3URL, queueConfig.QueueID)

	// Build the standard spored userdata (SSH key setup + spored installer)
	stdScript, buildErr := buildUserData(plat, &aws.LaunchConfig{
		InstanceType: instanceType,
		Region:       queueRegion,
	}, "", nil)
	var combinedScript string
	if buildErr == nil && stdScript != "" {
		// Append queue runner after spored installer (strip duplicate #!/bin/bash header)
		queuePart := queueRunnerScript
		if len(queuePart) > 3 && queuePart[:2] == "#!" {
			// Find end of first line to strip shebang
			nl := 0
			for i, c := range queuePart {
				if c == '\n' {
					nl = i + 1
					break
				}
			}
			queuePart = queuePart[nl:]
		}
		combinedScript = stdScript + "\n\n# === Batch queue runner ===\n" + queuePart
	} else {
		combinedScript = queueRunnerScript
	}
	launchConfig.UserData = encodeUserData(combinedScript)

	// Zombie-instance guard (shared helper).
	if err := guardZombieInstance(launchConfig); err != nil {
		return err
	}

	// Set up SSH key pair if not specified
	if launchConfig.KeyName == "" {
		keyName, err := setupSSHKey(ctx, awsClient, queueRegion, launchConfig.AMI, plat)
		if err != nil {
			return fmt.Errorf("failed to setup SSH key: %w", err)
		}
		launchConfig.KeyName = keyName
	}

	// --instance-profile (#550) takes precedence over --iam-role, and both are
	// attached verbatim. Otherwise the queue gets a scoped role that can write
	// its results (#1344), never the shared spored-instance-role.
	profile, err := batchQueueInstanceProfile(ctx, awsClient, instanceProfile, iamRole, scheduleBucket, queueConfig)
	if err != nil {
		return fmt.Errorf("failed to set up the batch queue's IAM role: %w", err)
	}
	launchConfig.IamInstanceProfile = profile

	// Launch instance
	fmt.Fprintf(os.Stderr, "\n🚀 Launching instance...\n")
	instance, err := awsClient.Launch(ctx, *launchConfig)
	if err != nil {
		return fmt.Errorf("failed to launch instance: %w", err)
	}

	// Write instance ID to file for workflow integration
	if err := writeOutputID(instance.InstanceID, outputIDFile); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Failed to write instance ID to file: %v\n", err)
	}

	fmt.Fprintf(os.Stderr, "\n✅ Batch queue instance launched!\n\n")
	fmt.Fprintf(os.Stderr, "Queue ID:       %s\n", queueConfig.QueueID)
	fmt.Fprintf(os.Stderr, "Instance ID:    %s\n", instance.InstanceID)
	fmt.Fprintf(os.Stderr, "Instance Type:  %s\n", instanceType)
	fmt.Fprintf(os.Stderr, "Region:         %s\n", queueRegion)
	fmt.Fprintf(os.Stderr, "Total Jobs:     %d\n", len(queueConfig.Jobs))
	fmt.Fprintf(os.Stderr, "Global Timeout: %s\n", queueConfig.GlobalTimeout)
	fmt.Fprintf(os.Stderr, "\n")
	fmt.Fprintf(os.Stderr, "The instance will execute jobs sequentially according to dependencies.\n")
	fmt.Fprintf(os.Stderr, "Results will be uploaded to: %s/%s/\n", queueConfig.ResultS3Bucket, queueConfig.ResultS3Prefix)
	fmt.Fprintf(os.Stderr, "\n")
	fmt.Fprintf(os.Stderr, "To check queue status:\n")
	fmt.Fprintf(os.Stderr, "  spawn queue status %s\n\n", instance.InstanceID)
	fmt.Fprintf(os.Stderr, "To download results:\n")
	fmt.Fprintf(os.Stderr, "  spawn queue results %s --output ./results/\n", queueConfig.QueueID)
	fmt.Fprintf(os.Stderr, "\n")

	return nil
}

// batchQueueLaunchConfig is the batch-queue instance's launch config, with
// --tag and --team merged in as a single launch merges them (#1356). The
// caller sets its region, AMI and user data.
func batchQueueLaunchConfig(ctx context.Context, queueConfig *queue.QueueConfig) (*aws.LaunchConfig, error) {
	instanceName := name
	if instanceName == "" {
		instanceName = fmt.Sprintf("%s-%s", queueConfig.QueueName, queueConfig.QueueID)
	}
	launchConfig := &aws.LaunchConfig{
		// --allow-block-public-access (#1691).
		AllowBlockPublicAccess: allowBlockPublicAccess,
		Name:                   instanceName,
		InstanceType:           instanceType,
		KeyName:                keyPair,
		Spot:                   spot,
		SpotMaxPrice:           spotMaxPrice,
		Hibernate:              hibernate,
		TTL:                    queueConfig.GlobalTimeout, // Use global timeout as TTL
		DNSName:                instanceName,
	}

	// Add network config if specified (sgIDs may be empty — let spawn auto-create)
	if len(sgIDs) > 0 {
		launchConfig.SecurityGroupIDs = sgIDs
	}
	if subnetID != "" {
		launchConfig.SubnetID = subnetID
	}

	if err := applyLaunchFlagTags(ctx, launchConfig); err != nil {
		return nil, err
	}
	return launchConfig, nil
}
