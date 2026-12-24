// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"net/http"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Ensure MapBoxProvider satisfies various provider interfaces.
var _ provider.Provider = &MapBoxProvider{}
var _ provider.ProviderWithListResources = &MapBoxProvider{}
var _ provider.ProviderWithEphemeralResources = &MapBoxProvider{}

// MapBoxProvider defines the provider implementation.
type MapBoxProvider struct {
	// version is set to the provider version on release, "dev" when the
	// provider is built and ran locally, and "test" when running acceptance
	// testing.
	version string
}

// MapBoxProviderModel describes the provider data model.
type MapBoxProviderModel struct {
	AccessToken types.String `tfsdk:"access_token"`
}

func (p *MapBoxProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "mapbox"
	resp.Version = p.version
}

func (p *MapBoxProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"access_token": schema.StringAttribute{
				MarkdownDescription: "Access token to authenticate to mapbox with",
				Optional:            true,
				Sensitive:           true,
			},
		},
	}
}

func (p *MapBoxProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	accessToken := os.Getenv("MAPBOX_ACCESS_TOKEN")

	var data MapBoxProviderModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	// Configuration values are now available.
	// if data.AccessToken.IsNull() { /* ... */ }

	// Example client configuration for data sources and resources
	client := &Client{
		HTTPClient: &http.Client{Timeout: httpTimeout},
	}

	tokenSource := "MAPBOX_ACCESS_TOKEN environment variable"
	if data.AccessToken.ValueString() != "" {
		accessToken = data.AccessToken.ValueString()
		tokenSource = "provider configuration"
	}

	if accessToken == "" {
		resp.Diagnostics.AddError(
			"Missing Access Token Configuration",
			"While configuring the provider, the API token was not found in "+
				"the MAPBOX_ACCESS_TOKEN environment variable or provider "+
				"configuration block access_token attribute.",
		)
		// Not returning early allows the logic to collect all errors.
	} else {
		tflog.Debug(ctx, "configured Mapbox client", map[string]any{"access_token_source": tokenSource})
	}

	client.AccessToken = &accessToken
	resp.DataSourceData = client
	resp.ResourceData = client
	resp.ListResourceData = client
	resp.EphemeralResourceData = client
}

func (p *MapBoxProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewTokenResource,
	}
}

func (p *MapBoxProvider) EphemeralResources(ctx context.Context) []func() ephemeral.EphemeralResource {
	return []func() ephemeral.EphemeralResource{
		NewTokenEphemeralResource,
	}
}

func (p *MapBoxProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		// NewExampleDataSource,
	}
}

func (p *MapBoxProvider) ListResources(ctx context.Context) []func() list.ListResource {
	return []func() list.ListResource{
		NewTokenListResource,
	}
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &MapBoxProvider{
			version: version,
		}
	}
}
