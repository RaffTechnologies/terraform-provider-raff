package provider

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	raff "github.com/rafftechnologies/raff-go"
	"github.com/rafftechnologies/raff-go/spec"
)

func loadBalancerComputedSchema() map[string]*schema.Schema {
	text := func(desc string) *schema.Schema {
		return &schema.Schema{Type: schema.TypeString, Computed: true, Description: desc}
	}
	number := func(desc string) *schema.Schema {
		return &schema.Schema{Type: schema.TypeInt, Computed: true, Description: desc}
	}
	list := func(desc string) *schema.Schema {
		return &schema.Schema{Type: schema.TypeList, Computed: true, Description: desc, Elem: &schema.Schema{Type: schema.TypeString}}
	}
	return map[string]*schema.Schema{
		"id":                    text("Load balancer ID."),
		"name":                  text(""),
		"account_id":            text(""),
		"project_id":            text(""),
		"vpc_id":                text("VPC of the load balancer and its servers."),
		"vpc_name":              text(""),
		"region":                text(""),
		"status":                text("`creating`, `active`, `updating`, `failed` or `deleting`."),
		"status_detail":         text("Why the status is `failed`, or which server could not join the VPC."),
		"public_ip":             text("Public IPv4 address."),
		"server_ids":            list("Servers picked one by one."),
		"tag_id":                text("The tag whose servers get the visitors."),
		"standby_region":        text("Servers of this region get visitors only while no other server answers."),
		"size":                  text("`small`, `medium` or `large`."),
		"ha_enabled":            {Type: schema.TypeBool, Computed: true, Description: "Whether it has a backup gateway."},
		"connecting_server_ids": list("Servers that are still joining the VPC."),
		"gateways_online":       number("How many gateways are up, of 1, or of 2 with `ha_enabled`."),
		"connections":           number("Connections open now."),
		"max_connections":       number("Connections it holds open at the same time."),
		"price_per_hour":        {Type: schema.TypeFloat, Computed: true},
		"price_per_month":       {Type: schema.TypeFloat, Computed: true},
		"billing_type":          text("`payg` or `subscription`, as it was ordered."),
		"created_at":            text(""),
		"updated_at":            text(""),
		"listener": {
			Type: schema.TypeList, Computed: true, Description: "The open ports.",
			Elem: &schema.Resource{Schema: map[string]*schema.Schema{
				"port":           number(""),
				"target_port":    number("Port on the servers."),
				"balance":        text(""),
				"proxy_protocol": {Type: schema.TypeBool, Computed: true},
				"allowed_cidrs":  list("Who may connect. Empty means everyone."),
				"health_check": {
					Type: schema.TypeList, Computed: true,
					Elem: &schema.Resource{Schema: map[string]*schema.Schema{
						"type": text(""), "path": text(""), "interval": number("Seconds between two checks."), "fall": number(""), "rise": number(""),
					}},
				},
			}},
		},
	}
}

func dataSourceLoadBalancer() *schema.Resource {
	s := loadBalancerComputedSchema()
	s["id"] = &schema.Schema{Type: schema.TypeString, Required: true, ValidateFunc: validation.IsUUID, Description: "Load balancer ID."}
	return &schema.Resource{
		Description: "Reads a single Raff load balancer by ID.",
		ReadContext: dataSourceLoadBalancerRead,
		Schema:      s,
	}
}

func dataSourceLoadBalancerRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	lb, _, err := meta.(*raff.Client).LoadBalancers.Get(ctx, d.Get("id").(string))
	if err != nil {
		return diag.FromErr(err)
	}
	d.SetId(lb.ID.String())
	for k, v := range loadBalancerToMap(lb) {
		if err := d.Set(k, v); err != nil {
			return diag.Errorf("%s: %s", k, err)
		}
	}
	return nil
}

func dataSourceLoadBalancers() *schema.Resource {
	return &schema.Resource{
		Description: "Lists the Raff load balancers in every project the API key can see, or in one VPC.",
		ReadContext: dataSourceLoadBalancersRead,
		Schema: map[string]*schema.Schema{
			"vpc_id": {
				Type:         schema.TypeString,
				Optional:     true,
				ValidateFunc: validation.IsUUID,
				Description:  "Only the load balancers of this VPC.",
			},
			"load_balancers": {
				Type:     schema.TypeList,
				Computed: true,
				Elem:     &schema.Resource{Schema: loadBalancerComputedSchema()},
			},
		},
	}
}

func dataSourceLoadBalancersRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	opts := &raff.LoadBalancerListOptions{}
	id := "load_balancers"
	if v := d.Get("vpc_id").(string); v != "" {
		vpcID, err := uuid.Parse(v)
		if err != nil {
			return diag.Errorf("vpc_id: %s", err)
		}
		opts.VpcID = &vpcID
		id += "/" + v
	}
	lbs, _, err := meta.(*raff.Client).LoadBalancers.List(ctx, opts)
	if err != nil {
		return diag.FromErr(err)
	}
	out := make([]map[string]any, 0, len(lbs))
	for i := range lbs {
		out = append(out, loadBalancerToMap(&lbs[i]))
	}
	d.SetId(id)
	if err := d.Set("load_balancers", out); err != nil {
		return diag.FromErr(err)
	}
	return nil
}

func loadBalancerToMap(lb *raff.LoadBalancer) map[string]any {
	servers := []string{}
	if lb.Targets.ServerIds != nil {
		for _, id := range *lb.Targets.ServerIds {
			servers = append(servers, id.String())
		}
	}
	joining := []string{}
	if lb.ConnectingServerIds != nil {
		for _, id := range *lb.ConnectingServerIds {
			joining = append(joining, id.String())
		}
	}
	listeners := make([]map[string]any, 0, len(lb.Listeners))
	for _, l := range lb.Listeners {
		m := map[string]any{"port": l.Port, "target_port": intOr(l.TargetPort, l.Port), "balance": string(spec.LoadBalancerListenerBalanceRoundrobin),
			"proxy_protocol": l.ProxyProtocol != nil && *l.ProxyProtocol, "allowed_cidrs": []string{}}
		if l.Balance != nil {
			m["balance"] = string(*l.Balance)
		}
		if l.AllowedCidrs != nil {
			m["allowed_cidrs"] = *l.AllowedCidrs
		}
		if h := l.HealthCheck; h != nil {
			kind := string(spec.LoadBalancerHealthCheckTypeTCP)
			if h.Type != nil {
				kind = string(*h.Type)
			}
			m["health_check"] = []map[string]any{{"type": kind, "path": raff.StringValue(h.Path), "interval": intOr(h.IntervalS, lbCheckInterval),
				"fall": intOr(h.Fall, lbCheckFall), "rise": intOr(h.Rise, lbCheckRise)}}
		}
		listeners = append(listeners, m)
	}
	m := map[string]any{
		"id": lb.ID.String(), "name": lb.Name, "project_id": lb.ProjectID.String(), "vpc_id": lb.VpcID.String(),
		"vpc_name": raff.StringValue(lb.VpcName), "region": lb.Region, "status": lb.Status, "status_detail": raff.StringValue(lb.StatusDetail),
		"public_ip": lb.PublicIP, "server_ids": servers, "tag_id": raff.StringValue(lb.Targets.TagID), "listener": listeners,
		"standby_region": raff.StringValue(lb.Targets.StandbyRegion), "size": string(lb.Size), "ha_enabled": lb.HaEnabled, "billing_type": string(lb.BillingType), "connecting_server_ids": joining,
		"gateways_online": intOr(lb.GatewaysOnline, 0), "connections": intOr(lb.Connections, 0), "max_connections": intOr(lb.MaxConnections, 0),
	}
	if lb.AccountID != nil {
		m["account_id"] = lb.AccountID.String()
	}
	if lb.PricePerHour != nil {
		m["price_per_hour"] = *lb.PricePerHour
	}
	if lb.PricePerMonth != nil {
		m["price_per_month"] = *lb.PricePerMonth
	}
	if lb.CreatedAt != nil {
		m["created_at"] = lb.CreatedAt.UTC().Format(time.RFC3339)
	}
	if lb.UpdatedAt != nil {
		m["updated_at"] = lb.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return m
}
