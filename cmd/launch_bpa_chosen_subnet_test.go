package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
)

// #1702 review: a subnet spawn chose before the BPA check (resolveEFASubnet
// for `--efa --az`, resolveVPCSubnet for `--vpc --az`, through
// useSubnetChoice) must not look like one the caller named. In the default
// VPC as AWS creates it, with an exclusion on the other default subnet, the
// launch into spawn's choice is warned about, not refused, because the
// caller could launch into the excluded subnet instead. The same launch
// naming the subnet itself is refused.

// bpaChosenAWS is efaSubnetAWS (the EFA path's reads, refusing every
// mutating call) with VPC Block Public Access on (block-ingress) in the
// untouched default VPC vpc-default: subnets subnet-d1 (us-east-1a) and
// subnet-d2 (us-east-1b), both default subnets this account owns, only the
// main route table (local, and 0.0.0.0/0 to an internet gateway), no
// endpoints, and an allow-bidirectional exclusion on subnet-d2.
type bpaChosenAWS struct {
	efa *efaSubnetAWS
}

func (f bpaChosenAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	const ns = `xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"`
	filters := map[string][]string{}
	for i := 1; form.Get(fmt.Sprintf("Filter.%d.Name", i)) != ""; i++ {
		name := form.Get(fmt.Sprintf("Filter.%d.Name", i))
		for j := 1; form.Get(fmt.Sprintf("Filter.%d.Value.%d", i, j)) != ""; j++ {
			filters[name] = append(filters[name], form.Get(fmt.Sprintf("Filter.%d.Value.%d", i, j)))
		}
	}
	subnet := func(id, az string) string {
		return `<item><subnetId>` + id + `</subnetId><vpcId>vpc-default</vpcId><availabilityZone>` + az +
			`</availabilityZone><availableIpAddressCount>100</availableIpAddressCount><ownerId>123456789012</ownerId><defaultForAz>true</defaultForAz></item>`
	}
	both := subnet("subnet-d1", "us-east-1a") + subnet("subnet-d2", "us-east-1b")
	var out string
	switch form.Get("Action") {
	case "DescribeVpcBlockPublicAccessOptions":
		out = `<DescribeVpcBlockPublicAccessOptionsResponse ` + ns + `><requestId>r</requestId><vpcBlockPublicAccessOptions>` +
			`<awsRegion>us-east-1</awsRegion><internetGatewayBlockMode>block-ingress</internetGatewayBlockMode><state>update-complete</state>` +
			`<exclusionsAllowed>allowed</exclusionsAllowed><managedBy>account</managedBy></vpcBlockPublicAccessOptions></DescribeVpcBlockPublicAccessOptionsResponse>`
	case "DescribeVpcBlockPublicAccessExclusions":
		out = `<DescribeVpcBlockPublicAccessExclusionsResponse ` + ns + `><requestId>r</requestId><vpcBlockPublicAccessExclusionSet>` +
			`<item><exclusionId>exclusion-d2</exclusionId><resourceArn>arn:aws:ec2:us-east-1:123456789012:subnet/subnet-d2</resourceArn>` +
			`<internetGatewayExclusionMode>allow-bidirectional</internetGatewayExclusionMode><state>create-complete</state></item>` +
			`</vpcBlockPublicAccessExclusionSet></DescribeVpcBlockPublicAccessExclusionsResponse>`
	case "DescribeRouteTables":
		out = `<DescribeRouteTablesResponse ` + ns + `><requestId>r</requestId><routeTableSet><item><routeTableId>rtb-main</routeTableId>` +
			`<vpcId>vpc-default</vpcId><routeSet><item><destinationCidrBlock>172.31.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId>` +
			`<state>active</state></item><item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>igw-1</gatewayId><state>active</state></item>` +
			`</routeSet><associationSet><item><routeTableAssociationId>a-1</routeTableAssociationId><routeTableId>rtb-main</routeTableId><main>true</main></item>` +
			`</associationSet></item></routeTableSet></DescribeRouteTablesResponse>`
	case "DescribeVpcEndpoints":
		out = `<DescribeVpcEndpointsResponse ` + ns + `><requestId>r</requestId><vpcEndpointSet/></DescribeVpcEndpointsResponse>`
	case "DescribeSubnets":
		switch {
		case form.Get("SubnetId.1") == "subnet-d1":
			out = subnet("subnet-d1", "us-east-1a")
		case len(filters["subnet-id"]) > 0, len(filters["vpc-id"]) > 0 && len(filters["availability-zone"]) == 0:
			// The exclusions' subnets, and the VPC's subnets (owners).
			out = both
		}
		if out != "" {
			out = `<DescribeSubnetsResponse ` + ns + `><requestId>r</requestId><subnetSet>` + out + `</subnetSet></DescribeSubnetsResponse>`
		}
	}
	if out == "" {
		// The EFA path's own reads, and its refusal of anything mutating.
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.efa.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	_, _ = w.Write([]byte(out)) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter, go.lang.security.injection.raw-html-format.raw-html-format -- test fixture: a fake EC2 Query API answering the SDK in XML, not HTML served to a browser
}

// bpaChecks records the real BPA check's verdicts on the launch path.
type bpaChecks struct {
	mu     sync.Mutex
	cfgs   []aws.LaunchConfig
	checks []aws.BPACheck
	errs   []error
}

func recordBPAChecks(t *testing.T) *bpaChecks {
	t.Helper()
	rec := &bpaChecks{}
	prev := preflightBlockPublicAccessFor
	preflightBlockPublicAccessFor = func(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig, out io.Writer) (aws.BPACheck, error) {
		check, err := c.PreflightBlockPublicAccess(ctx, cfg, io.Discard)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.cfgs, rec.checks, rec.errs = append(rec.cfgs, *cfg), append(rec.checks, check), append(rec.errs, err)
		return check, err
	}
	t.Cleanup(func() { preflightBlockPublicAccessFor = prev })
	return rec
}

func TestBPAWarnsAboutASubnetTheCLIChose(t *testing.T) {
	efaFlags := map[string]string{"az": "us-east-1a"}
	cases := []struct {
		name    string
		flags   func(t *testing.T)
		refused bool
	}{
		{"--efa --az", func(t *testing.T) { setEFALaunchFlags(t, efaFlags) }, false},
		{"--vpc (the default VPC) --az", func(t *testing.T) {
			for k, v := range map[string]string{"instance-type": "c7i.large", "region": "us-east-1", "ttl": "1h", "name": "box", "yes": "true",
				"no-dns": "true", "ami": "ami-0123456789abcdef0", "os": "linux", "vpc": "vpc-default", "az": "us-east-1a"} {
				setLaunchFlag(t, k, v)
			}
		}, false},
		// The caller names the same subnet: the other subnet is not theirs
		// to pick, so this is the untouched default VPC, refused.
		{"--subnet-id", func(t *testing.T) {
			setEFALaunchFlags(t, map[string]string{"subnet-id": "subnet-d1"})
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			efa := &efaSubnetAWS{subnets: []efaSubnetFixture{
				{id: "subnet-d1", vpc: "vpc-default", az: "us-east-1a", free: 100},
				{id: "subnet-d2", vpc: "vpc-default", az: "us-east-1b", free: 100},
			}}
			serveEFASubnetAWS(t, efa)
			// serveEFASubnetAWS points the SDK at efa; point it at the BPA
			// world, which answers the BPA reads and passes the rest on.
			srv := httptest.NewServer(bpaChosenAWS{efa: efa})
			t.Cleanup(srv.Close)
			t.Setenv("AWS_ENDPOINT_URL", srv.URL)
			rec := recordBPAChecks(t)
			c.flags(t)
			err := runLaunch(launchCmd, nil)
			if len(rec.checks) == 0 {
				t.Fatalf("the BPA check never ran (runLaunch = %v)", err)
			}
			cfg, check := rec.cfgs[0], rec.checks[0]
			if cfg.SubnetID != "subnet-d1" || cfg.SubnetChosen == c.refused {
				t.Errorf("checked subnet %q, chosen by spawn %v; want subnet-d1, chosen %v", cfg.SubnetID, cfg.SubnetChosen, !c.refused)
			}
			if got := errors.Is(err, aws.ErrBlockPublicAccess); got != c.refused || check.Blocked != c.refused || check.Likely == c.refused {
				t.Errorf("refused %v (blocked %v, warned %v, %v); want refused %v", got, check.Blocked, check.Likely, err, c.refused)
			}
			if m := efa.mutating(); len(m) != 0 && c.refused {
				t.Errorf("mutating call(s) before the refusal: %v", m)
			}
		})
	}
}
