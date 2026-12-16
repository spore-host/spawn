package sdkanswer

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

// A call on a done context fails with the context's error and never reaches
// the answer, as a real client's would never reach the service; a live one
// is answered.
func TestADoneContextIsNotAnswered(t *testing.T) {
	answered := 0
	c := ec2.NewFromConfig(Config("us-west-2", func(string, string, any) (any, error) { answered++; return nil, nil }))
	in := &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-1")}
	if _, err := c.DeleteVolume(context.Background(), in); err != nil || answered != 1 {
		t.Fatalf("a live call: err %v, answered %d", err, answered)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.DeleteVolume(ctx, in); !errors.Is(err, context.Canceled) || answered != 1 {
		t.Errorf("a cancelled call: err %v, answered %d; want context.Canceled, not answered", err, answered)
	}
}
