package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	raff "github.com/rafftechnologies/raff-go"
)

func dataSourceDatabase() *schema.Resource {
	return &schema.Resource{
		Description: "Reads an existing managed database by its short `database_id` or by `name`.",
		ReadContext: dataSourceDatabaseRead,
		Schema: map[string]*schema.Schema{
			"database_id":           {Type: schema.TypeString, Optional: true, Computed: true, ExactlyOneOf: []string{"database_id", "name"}, Description: "Short database ID."},
			"name":                  {Type: schema.TypeString, Optional: true, Computed: true, ExactlyOneOf: []string{"database_id", "name"}, Description: "Database name."},
			"engine":                {Type: schema.TypeString, Computed: true},
			"engine_version":        {Type: schema.TypeString, Computed: true},
			"server_version":        {Type: schema.TypeString, Computed: true, Description: "Full version the running server reports, e.g. `18.6`. Empty until the first reading after creation."},
			"upgrade_versions":      {Type: schema.TypeList, Computed: true, Elem: &schema.Schema{Type: schema.TypeString}, Description: "Major versions this database can be upgraded to, newest first. Empty when there is none."},
			"maintenance_day":       {Type: schema.TypeInt, Computed: true, Description: "Day of the weekly one-hour maintenance window in which Raff installs planned updates, UTC: 0 (Sunday) to 6 (Saturday)."},
			"maintenance_hour":      {Type: schema.TypeInt, Computed: true, Description: "Start hour of the weekly maintenance window, 0 to 23 (UTC)."},
			"maintenance_auto":      {Type: schema.TypeBool, Computed: true, Description: "True while Raff picks the maintenance window (always on the free plan)."},
			"status":                {Type: schema.TypeString, Computed: true},
			"plan_id":               {Type: schema.TypeInt, Computed: true},
			"storage_gb":            {Type: schema.TypeInt, Computed: true},
			"is_free":               {Type: schema.TypeBool, Computed: true},
			"host":                  {Type: schema.TypeString, Computed: true},
			"port":                  {Type: schema.TypeInt, Computed: true},
			"public_host":           {Type: schema.TypeString, Computed: true, Description: "Public hostname. Empty while public access is off. It can also be empty for a few minutes after public access is turned on, while the public address is being opened; it fills in on the next refresh."},
			"public_port":           {Type: schema.TypeInt, Computed: true, Description: "Public port. 0 while public access is off. It can also be 0 for a few minutes after public access is turned on, while the public address is being opened; it fills in on the next refresh."},
			"username":              {Type: schema.TypeString, Computed: true},
			"password":              {Type: schema.TypeString, Computed: true, Sensitive: true},
			"database_name":         {Type: schema.TypeString, Computed: true},
			"connection_uri":        {Type: schema.TypeString, Computed: true, Sensitive: true},
			"public_connection_uri": {Type: schema.TypeString, Computed: true, Sensitive: true},

			// Read address: a PostgreSQL with read replicas; empty otherwise.
			"read_host":                  {Type: schema.TypeString, Computed: true, Description: "Private hostname of the read address: PostgreSQL with read replicas, inside the VPC. Empty otherwise."},
			"read_port":                  {Type: schema.TypeInt, Computed: true, Description: "Private port of the read address (5433). 0 when there is none."},
			"read_connection_uri":        {Type: schema.TypeString, Computed: true, Sensitive: true},
			"public_read_host":           {Type: schema.TypeString, Computed: true, Description: "Public hostname of the read address (the `-ro` name). Empty without read replicas, while public access is off or while the public address is being opened."},
			"public_read_port":           {Type: schema.TypeInt, Computed: true, Description: "Public port of the read address (5432). 0 when there is none."},
			"public_read_connection_uri": {Type: schema.TypeString, Computed: true, Sensitive: true},
		},
	}
}

func dataSourceDatabaseRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	id := d.Get("database_id").(string)
	if id == "" {
		name := d.Get("name").(string)
		dbs, _, err := client.Databases.List(ctx, nil)
		if err != nil {
			return diag.FromErr(err)
		}
		for _, db := range dbs {
			if raff.StringValue(db.Name) == name {
				id = raff.StringValue(db.DatabaseID)
				break
			}
		}
		if id == "" {
			return diag.FromErr(fmt.Errorf("no database named %q", name))
		}
	}
	db, _, err := client.Databases.Get(ctx, id)
	if err != nil {
		return diag.FromErr(err)
	}
	d.SetId(raff.StringValue(db.DatabaseID))
	d.Set("database_id", raff.StringValue(db.DatabaseID))
	d.Set("name", raff.StringValue(db.Name))
	if db.Engine != nil {
		d.Set("engine", string(*db.Engine))
	}
	d.Set("engine_version", raff.StringValue(db.EngineVersion))
	d.Set("server_version", raff.StringValue(db.ServerVersion))
	d.Set("upgrade_versions", databaseUpgradeVersions(db))
	setDatabaseMaintenance(ctx, d, client)
	if db.Status != nil {
		d.Set("status", string(*db.Status))
	}
	d.Set("plan_id", raff.IntValue(db.PlanID))
	d.Set("storage_gb", raff.IntValue(db.StorageGb))
	d.Set("is_free", raff.BoolValue(db.IsFree))
	d.Set("host", raff.StringValue(db.ConnectionHost))
	d.Set("port", raff.IntValue(db.ConnectionPort))
	d.Set("public_host", raff.StringValue(db.PublicDNSHostname))
	d.Set("public_port", raff.IntValue(db.PublicPort))
	conn, _, err := client.Databases.Connection(ctx, d.Id(), true)
	if err != nil {
		return diag.FromErr(err)
	}
	d.Set("username", raff.StringValue(conn.Username))
	d.Set("password", raff.StringValue(conn.Password))
	d.Set("database_name", raff.StringValue(conn.DatabaseName))
	d.Set("connection_uri", raff.StringValue(conn.ConnectionURI))
	d.Set("public_connection_uri", raff.StringValue(conn.PublicConnectionURI))
	d.Set("read_host", raff.StringValue(conn.ReadHost))
	d.Set("read_port", raff.IntValue(conn.ReadPort))
	d.Set("read_connection_uri", raff.StringValue(conn.ReadConnectionURI))
	d.Set("public_read_host", raff.StringValue(conn.PublicReadHost))
	d.Set("public_read_port", raff.IntValue(conn.PublicReadPort))
	d.Set("public_read_connection_uri", raff.StringValue(conn.PublicReadConnectionURI))
	return nil
}

func dataSourceDatabasePlans() *schema.Resource {
	return &schema.Resource{
		Description: "Managed database plans with pricing. Use a plan `id` as `plan_id` on `raff_database`.",
		ReadContext: dataSourceDatabasePlansRead,
		Schema: map[string]*schema.Schema{
			"engine": {Type: schema.TypeString, Optional: true, Description: "Only plans of this engine."},
			"plans": {
				Type:     schema.TypeList,
				Computed: true,
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"id":              {Type: schema.TypeInt, Computed: true},
						"engine":          {Type: schema.TypeString, Computed: true},
						"name":            {Type: schema.TypeString, Computed: true},
						"vcpu":            {Type: schema.TypeInt, Computed: true, Description: "Whole vCPUs, rounded up. A plan with less than one vCPU gives its exact CPU in cpu_milli."},
						"cpu_milli":       {Type: schema.TypeInt, Computed: true, Description: "Exact CPU in millicores of a plan with less than one vCPU (the free plan: 500); 0 means vcpu applies."},
						"memory_gib":      {Type: schema.TypeInt, Computed: true},
						"memory_mib":      {Type: schema.TypeInt, Computed: true, Description: "Memory in MiB of a plan under 1 GiB (the free plan: 512); 0 means memory_gib applies."},
						"storage_gib":     {Type: schema.TypeInt, Computed: true},
						"is_free_tier":    {Type: schema.TypeBool, Computed: true},
						"max_connections": {Type: schema.TypeInt, Computed: true},
						"price_per_month": {Type: schema.TypeFloat, Computed: true},
						"price_per_hour":  {Type: schema.TypeFloat, Computed: true},
					},
				},
			},
		},
	}
}

func dataSourceDatabasePlansRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	engine := d.Get("engine").(string)
	plans, _, err := client.Databases.ListPlans(ctx, raff.DatabaseEngine(engine))
	if err != nil {
		return diag.FromErr(err)
	}
	items := make([]any, 0, len(plans.Plans))
	for _, p := range plans.Plans {
		items = append(items, map[string]any{
			"id":              p.ID,
			"engine":          string(p.Engine),
			"name":            p.Name,
			"vcpu":            p.Vcpu,
			"cpu_milli":       raff.IntValue(p.CPUMilli),
			"memory_gib":      p.MemoryGib,
			"memory_mib":      raff.IntValue(p.MemoryMib),
			"storage_gib":     p.StorageGib,
			"is_free_tier":    raff.BoolValue(p.IsFreeTier),
			"max_connections": raff.IntValue(p.MaxConnections),
			"price_per_month": float64(p.PricePerMonth),
			"price_per_hour":  float64(p.PricePerHour),
		})
	}
	d.SetId("database-plans-" + engine)
	d.Set("plans", items)
	return nil
}

func dataSourceDatabaseEngines() *schema.Resource {
	return &schema.Resource{
		Description: "Managed database engines and their versions.",
		ReadContext: dataSourceDatabaseEnginesRead,
		Schema: map[string]*schema.Schema{
			"engines": {
				Type:     schema.TypeList,
				Computed: true,
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"engine":       {Type: schema.TypeString, Computed: true},
						"display_name": {Type: schema.TypeString, Computed: true},
						"available":    {Type: schema.TypeBool, Computed: true},
						"versions":     {Type: schema.TypeList, Computed: true, Elem: &schema.Schema{Type: schema.TypeString}},
					},
				},
			},
		},
	}
}

func dataSourceDatabaseEnginesRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	client := meta.(*raff.Client)
	engines, _, err := client.Databases.ListEngines(ctx)
	if err != nil {
		return diag.FromErr(err)
	}
	items := make([]any, 0, len(engines))
	for _, e := range engines {
		engine := ""
		if e.Engine != nil {
			engine = string(*e.Engine)
		}
		versions := []string{}
		if e.Versions != nil {
			versions = *e.Versions
		}
		items = append(items, map[string]any{
			"engine":       engine,
			"display_name": raff.StringValue(e.DisplayName),
			"available":    raff.BoolValue(e.Available),
			"versions":     versions,
		})
	}
	d.SetId("database-engines")
	d.Set("engines", items)
	return nil
}
