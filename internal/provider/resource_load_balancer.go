package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/customdiff"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	raff "github.com/rafftechnologies/raff-go"
	"github.com/rafftechnologies/raff-go/spec"
)

// What the API uses for a health check that is left out.
const (
	lbCheckInterval = 2
	lbCheckFall     = 3
	lbCheckRise     = 2
)

func resourceLoadBalancer() *schema.Resource {
	port := validation.IntBetween(1, 65535)
	return &schema.Resource{
		Description: "Manages a Raff load balancer: one public address that shares visitors between servers of one VPC. " +
			"Its address changes only with `ip_id`, and when the load balancer is replaced, which a new `vpc_id` or `region` does.",
		CreateContext: resourceLoadBalancerCreate,
		ReadContext:   resourceLoadBalancerRead,
		UpdateContext: resourceLoadBalancerUpdate,
		DeleteContext: resourceLoadBalancerDelete,
		Importer:      &schema.ResourceImporter{StateContext: schema.ImportStatePassthroughContext},
		// Another size has another price: what reads them must not plan with the old ones.
		CustomizeDiff: customdiff.All(
			customdiff.ComputedIf("price_per_month", loadBalancerResizes),
			customdiff.ComputedIf("max_connections", loadBalancerResizes),
			customdiff.ComputedIf("public_ip", func(_ context.Context, d *schema.ResourceDiff, _ any) bool {
				return d.Id() != "" && d.HasChange("ip_id")
			}),
		),
		Timeouts: &schema.ResourceTimeout{
			Create: schema.DefaultTimeout(45 * time.Minute),
			Update: schema.DefaultTimeout(45 * time.Minute),
			Delete: schema.DefaultTimeout(15 * time.Minute),
		},

		Schema: map[string]*schema.Schema{
			"name": {
				Type:         schema.TypeString,
				Required:     true,
				ValidateFunc: validation.StringLenBetween(1, 64),
				Description:  "Name, up to 64 characters.",
			},
			"vpc_id": {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				ForceNew:     true,
				ExactlyOneOf: []string{"vpc_id", "new_vpc"},
				ValidateFunc: validation.IsUUID,
				Description: "VPC of the load balancer and its servers. Use this or `new_vpc`, which fills it. " +
					"A change replaces the load balancer, with a new address.",
			},
			"new_vpc": {
				Type:             schema.TypeList,
				Optional:         true,
				MaxItems:         1,
				DiffSuppressFunc: onlyOnCreate,
				Description: "Creates a VPC with the load balancer and adds the servers to it while they run. It counts only when the load balancer is created, " +
					"and a later change is ignored. Terraform does not manage this VPC: it stays after a destroy. To manage it, use a `raff_vpc` with `connect_servers`.",
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"name": {
						Type:         schema.TypeString,
						Required:     true,
						ValidateFunc: validation.StringLenBetween(1, 64),
						Description:  "Name of the VPC. No other VPC of the account may have it.",
					},
					"cidr": {
						Type:         schema.TypeString,
						Optional:     true,
						ValidateFunc: validation.IsCIDRNetwork(16, 28),
						Description:  "Private IPv4 range, /16 to /28, for example `10.20.0.0/24`. Left out, a free one is picked.",
					},
					"project_id": {
						Type:         schema.TypeString,
						Optional:     true,
						ValidateFunc: validation.IsUUID,
						Description:  "Project of the VPC and the load balancer. Left out, it is the project of the API key, or the default project.",
					},
				}},
			},
			"region": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
				ForceNew: true,
				Description: "Where the load balancer runs, for example `us-east` or `eu-central`. Left out, it goes where most of its servers are. " +
					"A change replaces the load balancer, with a new address.",
			},
			"ip_id": {
				Type:         schema.TypeString,
				Optional:     true,
				Computed:     true,
				ValidateFunc: validation.IsUUID,
				Description: "Public IPv4 address. For a new load balancer a free reserved one (`raff_ip` ID); left out, it gets a new address. " +
					"Changes in place, also to the address a server has now (`raff_ip` data source): some visitors may wait up to 20 seconds while it moves, and that server gets another address. " +
					"An address you did not reserve is gone after a change.",
			},
			"size": {
				Type:     schema.TypeString,
				Optional: true,
				Default:  string(spec.LoadBalancerSizeSmall),
				ValidateFunc: validation.StringInSlice([]string{string(spec.LoadBalancerSizeSmall), string(spec.LoadBalancerSizeMedium),
					string(spec.LoadBalancerSizeLarge)}, false),
				Description: "`small`, `medium` or `large`: how many connections it holds open at once. Changes in place, and the address stays. " +
					"When `billing_type` is `subscription`, a bigger one is paid for the rest of the period first.",
			},
			"ha_enabled": {
				Type:        schema.TypeBool,
				Optional:    true,
				Default:     false,
				Description: "A backup gateway that takes over when the first one stops, for twice the price. Toggles in place.",
			},
			"listener": {
				Type:        schema.TypeList,
				Required:    true,
				MinItems:    1,
				MaxItems:    20,
				Description: "A port to open. Repeat the block for more, up to 20.",
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"port": {
						Type:         schema.TypeInt,
						Required:     true,
						ValidateFunc: port,
						Description:  "Port visitors connect to. 135, 139, 445, 5985 and 5986 are blocked on public addresses.",
					},
					"protocol": {
						Type:     schema.TypeString,
						Optional: true,
						Default:  string(spec.LoadBalancerListenerProtocolTCP),
						ValidateFunc: validation.StringInSlice([]string{string(spec.LoadBalancerListenerProtocolTCP), string(spec.LoadBalancerListenerProtocolHTTP),
							string(spec.LoadBalancerListenerProtocolHTTPS)}, false),
						Description: "`tcp` passes everything on as it is, so the servers hold the certificate. `http` reads each request, for `sticky` and `rule`. " +
							"`https` does the same with a free certificate for each of `domains`, and the servers get plain HTTP. Next to an `https` port, port 80 must be `http` or left out.",
					},
					"target_port": {
						Type:             schema.TypeInt,
						Optional:         true,
						ValidateFunc:     port,
						DiffSuppressFunc: sameTargetPort,
						Description:      "Port on the servers. Defaults to `port`, or to 80 when `protocol` is `https`.",
					},
					"balance": {
						Type:         schema.TypeString,
						Optional:     true,
						Default:      string(spec.LoadBalancerListenerBalanceRoundrobin),
						ValidateFunc: validation.StringInSlice([]string{string(spec.LoadBalancerListenerBalanceRoundrobin), string(spec.LoadBalancerListenerBalanceLeastconn)}, false),
						Description:  "`roundrobin` gives each server its turn, `leastconn` picks the one with the fewest open connections.",
					},
					"proxy_protocol": {
						Type:        schema.TypeBool,
						Optional:    true,
						Default:     false,
						Description: "Tell the servers the visitor's address (PROXY protocol v2). Turn it on in the servers first. Only for `tcp`: with `http` and `https` the address is in `X-Forwarded-For`.",
					},
					"sticky": {
						Type:        schema.TypeBool,
						Optional:    true,
						Default:     false,
						Description: "Keep a visitor on the same server, with a cookie. Only for `http` and `https`.",
					},
					"rule": {
						Type:        schema.TypeList,
						Optional:    true,
						MaxItems:    20,
						Description: "Sends a domain, a path or both to another port or to other servers. The first one that fits wins, and everything else goes to the load balancer's servers. Only for `http` and `https`.",
						Elem: &schema.Resource{Schema: map[string]*schema.Schema{
							"domain": {
								Type:         schema.TypeString,
								Optional:     true,
								ValidateFunc: validateLBDomain,
								Description:  "The domain a visitor asks for. Left out, any. On an `https` port it must be one of `domains`.",
							},
							"path": {
								Type:         schema.TypeString,
								Optional:     true,
								ValidateFunc: validation.StringMatch(lbRulePathRe, "write a path like /api, with no slash at the end"),
								Description:  "The start of the path. `/api` also means `/api/users`, but not `/apis`. Left out, any.",
							},
							"target_port": {
								Type:         schema.TypeInt,
								Optional:     true,
								ValidateFunc: port,
								Description:  "Port on the servers. Defaults to the `target_port` of the listener.",
							},
							"server_ids": {
								Type:        schema.TypeSet,
								Optional:    true,
								Description: "Servers in the VPC that answer these visitors. Left out, the load balancer's own.",
								Elem:        &schema.Schema{Type: schema.TypeString, ValidateFunc: validation.IsUUID},
							},
						}},
					},
					"allowed_cidrs": {
						Type:        schema.TypeSet,
						Optional:    true,
						MaxItems:    50,
						Description: "IPv4 networks that may connect, for example `198.51.100.0/24`. Left out, everyone may.",
						Elem:        &schema.Schema{Type: schema.TypeString, ValidateFunc: validateIPv4Network},
					},
					"health_check": {
						Type:        schema.TypeList,
						Optional:    true,
						MaxItems:    1,
						Description: "How the load balancer sees that a server works. Left out, it opens a connection every 2 seconds.",
						Elem: &schema.Resource{Schema: map[string]*schema.Schema{
							"type": {
								Type:         schema.TypeString,
								Optional:     true,
								Default:      string(spec.LoadBalancerHealthCheckTypeTCP),
								ValidateFunc: validation.StringInSlice([]string{string(spec.LoadBalancerHealthCheckTypeTCP), string(spec.LoadBalancerHealthCheckTypeHTTP)}, false),
								Description:  "`tcp` opens a connection, `http` asks for `path` and expects an answer from 200 to 399.",
							},
							"path": {
								Type:             schema.TypeString,
								Optional:         true,
								DiffSuppressFunc: sameCheckPath,
								Description:      "Path of an `http` check. Defaults to `/`.",
							},
							"interval": {
								Type:         schema.TypeInt,
								Optional:     true,
								Default:      lbCheckInterval,
								ValidateFunc: validation.IntBetween(2, 300),
								Description:  "Seconds between two checks.",
							},
							"fall": {
								Type:         schema.TypeInt,
								Optional:     true,
								Default:      lbCheckFall,
								ValidateFunc: validation.IntBetween(1, 10),
								Description:  "Failed checks in a row until a server gets no new visitors.",
							},
							"rise": {
								Type:         schema.TypeInt,
								Optional:     true,
								Default:      lbCheckRise,
								ValidateFunc: validation.IntBetween(1, 10),
								Description:  "Good checks in a row until it gets visitors again.",
							},
						}},
					},
				}},
			},
			"domains": {
				Type:     schema.TypeSet,
				Optional: true,
				MaxItems: 50,
				Description: "Domains that get a free certificate for the `https` ports, each one by itself. Point each at `public_ip` with an A record: the certificate is made after that, and Terraform does not wait for it. " +
					"The `raff_load_balancer` data source shows how far each one is.",
				Elem: &schema.Schema{Type: schema.TypeString, ValidateFunc: validateLBDomain},
			},
			"server_ids": {
				Type:          schema.TypeSet,
				Optional:      true,
				MaxItems:      100,
				ConflictsWith: []string{"tag_id"},
				Description:   "Servers (`raff_vm` IDs) that get the visitors. Use this or `tag_id`. One outside the VPC is refused without `connect_servers`.",
				Elem:          &schema.Schema{Type: schema.TypeString, ValidateFunc: validation.IsUUID},
			},
			"tag_id": {
				Type:          schema.TypeString,
				Optional:      true,
				ConflictsWith: []string{"server_ids"},
				ValidateFunc:  validation.IsUUID,
				Description:   "Every server in the VPC with this tag (`raff_tag` ID) gets the visitors, also one tagged later.",
			},
			"standby_region": {
				Type:        schema.TypeString,
				Optional:    true,
				Description: "Servers of this region, for example `eu-central`, get visitors only while no other server answers. Left out, every server gets its turn.",
			},
			"connect_servers": {
				Type:        schema.TypeBool,
				Optional:    true,
				Description: "Add servers that are outside the VPC to it, while they run, whenever the servers or the tag change. With `new_vpc` the first ones always join.",
			},
			// Computed
			"public_ip": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "Public IPv4 address. Point your DNS record here.",
			},
			"status": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "`creating`, `active`, `updating`, `failed` or `deleting`.",
			},
			"project_id": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "Project, the same as the VPC's.",
			},
			"account_id": {
				Type:     schema.TypeString,
				Computed: true,
			},
			"max_connections": {
				Type:        schema.TypeInt,
				Computed:    true,
				Description: "Connections it holds open at the same time.",
			},
			"price_per_month": {
				Type:        schema.TypeFloat,
				Computed:    true,
				Description: "Monthly price in USD.",
			},
			"billing_type": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "`payg` or `subscription`, as it was ordered.",
			},
			"created_at": {
				Type:     schema.TypeString,
				Computed: true,
			},
		},
	}
}

// onlyOnCreate ignores a block once the load balancer exists, also one that was imported.
func onlyOnCreate(_, _, _ string, d *schema.ResourceData) bool { return d.Id() != "" }

func loadBalancerResizes(_ context.Context, d *schema.ResourceDiff, _ any) bool {
	return d.Id() != "" && d.HasChanges("size", "ha_enabled")
}

// sameTargetPort: a target_port that is left out is the port itself, and 80 for https.
func sameTargetPort(k, old, new string, d *schema.ResourceData) bool {
	listener := strings.TrimSuffix(k, "target_port")
	port := strconv.Itoa(d.Get(listener + "port").(int))
	if d.Get(listener+"protocol").(string) == string(spec.LoadBalancerListenerProtocolHTTPS) {
		port = "80"
	}
	return targetPortOr(old, port) == targetPortOr(new, port)
}

func targetPortOr(v, port string) string {
	if v == "" || v == "0" {
		return port
	}
	return v
}

// sameCheckPath: an http check with no path asks for "/".
func sameCheckPath(k, old, new string, d *schema.ResourceData) bool {
	return d.Get(strings.TrimSuffix(k, "path")+"type").(string) == string(spec.LoadBalancerHealthCheckTypeHTTP) && old == "/" && new == ""
}

var (
	lbDomainRe   = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)
	lbRulePathRe = regexp.MustCompile(`^/[^\s]*[^/\s]$`)
)

// validateLBDomain wants the form the API gives back, as validateIPv4Network does.
func validateLBDomain(v any, k string) ([]string, []error) {
	if d := v.(string); !lbDomainRe.MatchString(d) {
		return nil, []error{fmt.Errorf("%s: %q is not a domain; write every name by itself in lower case, for example shop.example.com, and one with other letters in its xn-- form", k, d)}
	}
	return nil, nil
}

// validateIPv4Network wants the form the API gives back, so that a plan shows no change that is none.
func validateIPv4Network(v any, k string) ([]string, []error) {
	p, err := netip.ParsePrefix(v.(string))
	if err != nil || !p.Addr().Is4() {
		return nil, []error{fmt.Errorf("%s: %q is not an IPv4 network; write 198.51.100.0/24, or 198.51.100.7/32 for one address", k, v)}
	}
	if want := p.Masked().String(); want != v.(string) {
		return nil, []error{fmt.Errorf("%s: write %q as %q", k, v, want)}
	}
	return nil, nil
}

func resourceLoadBalancerCreate(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	targets, err := expandLBTargets(d)
	if err != nil {
		return diag.FromErr(err)
	}
	size := raff.LoadBalancerSize(d.Get("size").(string))
	req := &raff.CreateLoadBalancerRequest{Name: d.Get("name").(string), Listeners: expandLBListeners(d.Get("listener").([]any)), Targets: targets,
		Size: &size, HaEnabled: raff.Bool(d.Get("ha_enabled").(bool))}
	if domains := stringSet(d.Get("domains")); len(domains) > 0 {
		req.Domains = &domains
	}
	if d.Get("connect_servers").(bool) {
		req.ConnectServers = raff.Bool(true)
	}
	if region := d.Get("region").(string); region != "" {
		req.Region = raff.String(region)
	}
	if ip := d.Get("ip_id").(string); ip != "" {
		id, err := uuid.Parse(ip)
		if err != nil {
			return diag.Errorf("ip_id: %s", err)
		}
		req.IPID = &id
	}
	if req.NewVpc, err = expandLBNewVPC(d.Get("new_vpc").([]any)); err != nil {
		return diag.FromErr(err)
	}
	if req.NewVpc == nil {
		vpcID, err := uuid.Parse(d.Get("vpc_id").(string))
		if err != nil {
			return diag.Errorf("vpc_id: %s", err)
		}
		req.VpcID = &vpcID
	}
	lb, _, err := client.LoadBalancers.Create(ctx, req)
	if err != nil {
		return diag.FromErr(err)
	}
	d.SetId(lb.ID.String())
	return waitForLoadBalancer(ctx, d, client, schema.TimeoutCreate)
}

// waitForLoadBalancer waits until the settings run, then saves what the API says.
func waitForLoadBalancer(ctx context.Context, d *schema.ResourceData, client *raff.Client, timeout string) diag.Diagnostics {
	waitCtx, cancel := context.WithTimeout(ctx, d.Timeout(timeout))
	defer cancel()
	lb, err := client.LoadBalancers.WaitForActive(waitCtx, d.Id())
	if err != nil {
		return diag.FromErr(err)
	}
	diags := setLoadBalancerState(d, lb)
	if why := raff.StringValue(lb.StatusDetail); why != "" {
		// It runs, but a server could not join the VPC. The next plan shows that server again.
		diags = append(diags, diag.Diagnostic{Severity: diag.Warning, Summary: fmt.Sprintf("Load balancer %s runs without one of its servers", lb.Name), Detail: why})
	}
	return diags
}

func resourceLoadBalancerRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	lb, _, err := meta.(*raff.Client).LoadBalancers.Get(ctx, d.Id())
	if isNotFound(err) || (err == nil && lb.Status == "deleting") {
		d.SetId("")
		return nil
	}
	if err != nil {
		return diag.FromErr(err)
	}
	return setLoadBalancerState(d, lb)
}

func resourceLoadBalancerUpdate(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	// Only what changed: the API checks every server it is sent, also one that left the VPC since.
	req := &raff.UpdateLoadBalancerRequest{}
	if d.HasChange("name") {
		req.Name = raff.String(d.Get("name").(string))
	}
	if d.HasChange("listener") {
		listeners := expandLBListeners(d.Get("listener").([]any))
		req.Listeners = &listeners
	}
	if d.HasChange("domains") {
		domains := stringSet(d.Get("domains"))
		req.Domains = &domains
	}
	connect := d.Get("connect_servers").(bool)
	if d.HasChanges("server_ids", "tag_id", "standby_region") || connect && d.HasChange("connect_servers") {
		targets, err := expandLBTargets(d)
		if err != nil {
			return diag.FromErr(err)
		}
		req.Targets = targets
		if connect {
			req.ConnectServers = raff.Bool(true)
		}
	}
	if connect && req.Listeners != nil && slices.ContainsFunc(*req.Listeners, rulesNameServers) {
		req.ConnectServers = raff.Bool(true) // a rule may name one from outside the VPC too
	}
	if d.HasChange("size") {
		size := raff.LoadBalancerSize(d.Get("size").(string))
		req.Size = &size
	}
	if d.HasChange("ha_enabled") {
		req.HaEnabled = raff.Bool(d.Get("ha_enabled").(bool))
	}
	newIP := d.HasChange("ip_id") && d.Get("ip_id").(string) != ""
	if *req == (raff.UpdateLoadBalancerRequest{}) && !newIP {
		return resourceLoadBalancerRead(ctx, d, meta) // connect_servers was taken out: nothing to tell the API
	}
	if *req != (raff.UpdateLoadBalancerRequest{}) {
		if _, _, err := client.LoadBalancers.Update(ctx, d.Id(), req); err != nil {
			d.Partial(true) // the state keeps what runs, so the next plan shows the change again
			return diag.FromErr(err)
		}
	}
	if newIP {
		if err := changeLoadBalancerIP(ctx, d, client); err != nil {
			d.Partial(true)
			return diag.FromErr(err)
		}
	}
	return waitForLoadBalancer(ctx, d, client, schema.TimeoutUpdate)
}

// changeLoadBalancerIP comes after the other changes: the API makes one at a time.
func changeLoadBalancerIP(ctx context.Context, d *schema.ResourceData, client *raff.Client) error {
	ip, err := uuid.Parse(d.Get("ip_id").(string))
	if err != nil {
		return fmt.Errorf("ip_id: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, d.Timeout(schema.TimeoutUpdate))
	defer cancel()
	if _, err := client.LoadBalancers.WaitForActive(waitCtx, d.Id()); err != nil {
		return err
	}
	gets := spec.ChangeLoadBalancerIPRequestServerGetsNewAddress
	if _, _, err := client.LoadBalancers.ChangeIP(ctx, d.Id(), &raff.ChangeLoadBalancerIPRequest{IPID: ip, ServerGets: &gets}); err != nil {
		return err
	}
	_, err = client.LoadBalancers.WaitForIP(waitCtx, d.Id())
	return err
}

func resourceLoadBalancerDelete(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	if _, err := client.LoadBalancers.Delete(ctx, d.Id()); err != nil {
		if isNotFound(err) {
			return nil
		}
		return diag.FromErr(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, d.Timeout(schema.TimeoutDelete))
	defer cancel()
	// The VPC and its addresses are free only when it is gone.
	if err := client.LoadBalancers.WaitForDeleted(waitCtx, d.Id()); err != nil {
		return diag.Errorf("load balancer %s is still being deleted: %s", d.Id(), err)
	}
	return nil
}

func isNotFound(err error) bool {
	var refused *raff.ErrorResponse
	return errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound
}

// expandLBTargets always answers a value: an empty one removes every server.
func expandLBTargets(d *schema.ResourceData) (*raff.LoadBalancerTargets, error) {
	targets := &raff.LoadBalancerTargets{}
	if r := d.Get("standby_region").(string); r != "" {
		targets.StandbyRegion = raff.String(r)
	}
	if tag := d.Get("tag_id").(string); tag != "" {
		targets.TagID = raff.String(tag)
		return targets, nil
	}
	ids := []uuid.UUID{}
	for _, v := range d.Get("server_ids").(*schema.Set).List() {
		id, err := uuid.Parse(v.(string))
		if err != nil {
			return nil, fmt.Errorf("server_ids: %w", err)
		}
		ids = append(ids, id)
	}
	targets.ServerIds = &ids
	return targets, nil
}

func expandLBNewVPC(blocks []any) (*raff.LoadBalancerNewVPC, error) {
	if len(blocks) == 0 || blocks[0] == nil {
		return nil, nil
	}
	m := blocks[0].(map[string]any)
	vpc := &raff.LoadBalancerNewVPC{Name: m["name"].(string)}
	if cidr := m["cidr"].(string); cidr != "" {
		vpc.Cidr = raff.String(cidr)
	}
	if p := m["project_id"].(string); p != "" {
		id, err := uuid.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("new_vpc: project_id: %w", err)
		}
		vpc.ProjectID = &id
	}
	return vpc, nil
}

// stringSet is never nil: an empty list removes everything.
func stringSet(v any) []string {
	out := []string{}
	for _, s := range v.(*schema.Set).List() {
		out = append(out, s.(string))
	}
	return out
}

func rulesNameServers(l raff.LoadBalancerListener) bool {
	return l.Rules != nil && slices.ContainsFunc(*l.Rules, func(r raff.LoadBalancerRule) bool { return r.ServerIds != nil })
}

func expandLBRules(blocks []any) *[]raff.LoadBalancerRule {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]raff.LoadBalancerRule, 0, len(blocks))
	for _, b := range blocks {
		var r raff.LoadBalancerRule
		m, _ := b.(map[string]any) // nil for an empty block: the API says what it needs
		if v, _ := m["domain"].(string); v != "" {
			r.Domain = raff.String(v)
		}
		if v, _ := m["path"].(string); v != "" {
			r.Path = raff.String(v)
		}
		if v, _ := m["target_port"].(int); v != 0 {
			r.TargetPort = raff.Int(v)
		}
		if set, ok := m["server_ids"].(*schema.Set); ok && set.Len() > 0 {
			ids := []uuid.UUID{}
			for _, v := range stringSet(set) {
				ids = append(ids, uuid.MustParse(v)) // validated in the schema
			}
			r.ServerIds = &ids
		}
		out = append(out, r)
	}
	return &out
}

func expandLBListeners(blocks []any) []raff.LoadBalancerListener {
	out := make([]raff.LoadBalancerListener, 0, len(blocks))
	for _, b := range blocks {
		m := b.(map[string]any)
		balance := spec.LoadBalancerListenerBalance(m["balance"].(string))
		protocol := spec.LoadBalancerListenerProtocol(m["protocol"].(string))
		cidrs := stringSet(m["allowed_cidrs"])
		l := raff.LoadBalancerListener{Port: m["port"].(int), Protocol: &protocol, Balance: &balance, ProxyProtocol: raff.Bool(m["proxy_protocol"].(bool)), AllowedCidrs: &cidrs,
			Sticky: raff.Bool(m["sticky"].(bool)), Rules: expandLBRules(m["rule"].([]any))}
		if t := m["target_port"].(int); t != 0 {
			l.TargetPort = raff.Int(t)
		}
		if checks := m["health_check"].([]any); len(checks) == 1 && checks[0] != nil {
			c := checks[0].(map[string]any)
			kind := spec.LoadBalancerHealthCheckType(c["type"].(string))
			h := &raff.LoadBalancerHealthCheck{Type: &kind, IntervalS: raff.Int(c["interval"].(int)), Fall: raff.Int(c["fall"].(int)), Rise: raff.Int(c["rise"].(int))}
			if p := c["path"].(string); p != "" {
				h.Path = raff.String(p)
			}
			l.HealthCheck = h
		}
		out = append(out, l)
	}
	return out
}

func setLoadBalancerState(d *schema.ResourceData, lb *raff.LoadBalancer) diag.Diagnostics {
	values := loadBalancerToMap(lb)
	delete(values, "id")
	listeners := values["listener"].([]map[string]any)
	for i, l := range listeners {
		// The API always names a check. One that is the default and that nobody wrote stays out of the state.
		had := d.Get(fmt.Sprintf("listener.%d.health_check.#", i)).(int) > 0
		if !had && isDefaultCheck(lb.Listeners[i].HealthCheck) {
			delete(l, "health_check")
		}
		for j, r := range l["rule"].([]map[string]any) {
			// The same for a rule's port that is the listener's: written down, it would not follow a change of that one.
			if d.Get(fmt.Sprintf("listener.%d.rule.%d.target_port", i, j)).(int) == 0 && r["target_port"] == l["target_port"] {
				delete(r, "target_port")
			}
		}
	}
	for _, k := range []string{"domain_states", "vpc_name", "price_per_hour", "connections", "gateways_online", "connecting_server_ids", "updated_at", "status_detail"} {
		delete(values, k) // they change by themselves, or a data source has them
	}
	for k, v := range values {
		if err := d.Set(k, v); err != nil {
			return diag.Errorf("%s: %s", k, err)
		}
	}
	return nil
}

func isDefaultCheck(h *raff.LoadBalancerHealthCheck) bool {
	return h == nil || (h.Type == nil || *h.Type == spec.LoadBalancerHealthCheckTypeTCP) && intOr(h.IntervalS, lbCheckInterval) == lbCheckInterval &&
		intOr(h.Fall, lbCheckFall) == lbCheckFall && intOr(h.Rise, lbCheckRise) == lbCheckRise
}

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}
