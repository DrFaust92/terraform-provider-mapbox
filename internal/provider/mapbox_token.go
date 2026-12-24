// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &TokenResource{}
var _ resource.ResourceWithImportState = &TokenResource{}
var _ resource.ResourceWithIdentity = &TokenResource{}
var _ resource.ResourceWithValidateConfig = &TokenResource{}
var _ resource.ResourceWithModifyPlan = &TokenResource{}

// publicScopes are the scopes a public (pk) token may carry. Mapbox returns the
// value of public tokens from the list API; any other scope makes the token
// secret (sk), whose value is only returned once, at creation.
var publicScopes = []string{
	"styles:tiles",
	"styles:read",
	"fonts:read",
	"datasets:read",
	"vision:read",
}

func NewTokenResource() resource.Resource {
	return &TokenResource{}
}

// TokenResource defines the resource implementation.
type TokenResource struct {
	client *Client
}

// TokenResourceModel describes the resource data model.
type TokenResourceModel struct {
	AllowedUrls types.Set    `tfsdk:"allowed_urls"`
	Id          types.String `tfsdk:"id"`
	Note        types.String `tfsdk:"note"`
	Scopes      types.Set    `tfsdk:"scopes"`
	StoreToken  types.Bool   `tfsdk:"store_token"`
	Token       types.String `tfsdk:"token"`
	TokenId     types.String `tfsdk:"token_id"`
	Username    types.String `tfsdk:"username"`
}

// TokenResourceIdentityModel describes the resource identity data model.
type TokenResourceIdentityModel struct {
	TokenId  types.String `tfsdk:"token_id"`
	Username types.String `tfsdk:"username"`
}

type tokenCreateBody struct {
	AllowedUrls []string `json:"allowedUrls,omitempty"`
	Id          *string  `json:"id,omitempty"`
	Note        string   `json:"note"`
	Scopes      []string `json:"scopes"`
	Token       *string  `json:"token,omitempty"`
}

func (r *TokenResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_token"
}

func (r *TokenResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		// This description is used by the documentation generator and the language server.
		MarkdownDescription: "Token resource",

		Attributes: map[string]schema.Attribute{
			"username": schema.StringAttribute{
				MarkdownDescription: "The username of the account for which to list scopes.",
				Required:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"note": schema.StringAttribute{
				MarkdownDescription: "A description for the token.",
				Required:            true,
			},
			"scopes": schema.SetAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "Specify the scopes that the new token will have. The authorizing token needs to have the same scopes as, or more scopes than, the new token you are creating.",
				Required:            true,
			},
			"allowed_urls": schema.SetAttribute{
				ElementType:         types.StringType,
				MarkdownDescription: "URLs that this token is allowed to work with.",
				Optional:            true,
			},
			"store_token": schema.BoolAttribute{
				MarkdownDescription: "Whether to store the token value in the Terraform state. Defaults to `true`. " +
					"Set to `false` to keep the value out of state and read it with the `mapbox_token` ephemeral resource instead. " +
					"Only supported for public tokens (scopes limited to `" + strings.Join(publicScopes, "`, `") + "`), " +
					"because Mapbox only returns the value of secret tokens at creation.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"token": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Token value. Null when `store_token` is `false`.",
				Sensitive:           true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"token_id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The Mapbox token ID, e.g. for the `mapbox_token` ephemeral resource.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Resource identifier in the form `<token_id>:<username>`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

func (r *TokenResource) IdentitySchema(ctx context.Context, req resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{
		Attributes: map[string]identityschema.Attribute{
			"token_id": identityschema.StringAttribute{
				RequiredForImport: true,
				Description:       "Token identifier.",
			},
			"username": identityschema.StringAttribute{
				RequiredForImport: true,
				Description:       "The username of the account that owns the token.",
			},
		},
	}
}

func (r *TokenResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data TokenResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.StoreToken.IsNull() || data.StoreToken.IsUnknown() || data.StoreToken.ValueBool() {
		return
	}

	if data.Scopes.IsNull() || data.Scopes.IsUnknown() {
		return
	}

	for _, elem := range data.Scopes.Elements() {
		scope, ok := elem.(types.String)
		if !ok || scope.IsNull() || scope.IsUnknown() {
			continue
		}
		if !slices.Contains(publicScopes, scope.ValueString()) {
			resp.Diagnostics.AddAttributeError(
				path.Root("store_token"),
				"Secret token value cannot be kept out of state",
				fmt.Sprintf("Scope %q makes this a secret token. Mapbox only returns the value of secret tokens once, "+
					"when they are created, so with store_token = false the value would be lost permanently. "+
					"Either set store_token = true or limit scopes to the public scopes: %s.",
					scope.ValueString(), strings.Join(publicScopes, ", ")),
			)
			return
		}
	}
}

// ModifyPlan plans token as null when store_token is false so that
// UseStateForUnknown does not carry a previously stored value forward.
func (r *TokenResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}

	var storeToken types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("store_token"), &storeToken)...)
	if resp.Diagnostics.HasError() || storeToken.IsUnknown() || storeToken.IsNull() || storeToken.ValueBool() {
		return
	}

	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("token"), types.StringNull())...)
}

func (r *TokenResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}

	client, ok := req.ProviderData.(*Client)

	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *Client, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)

		return
	}

	r.client = client
}

func (r *TokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data TokenResourceModel

	// Read Terraform plan data into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	if r.client == nil {
		resp.Diagnostics.AddError("Client Error", "Provider client is not configured")
		return
	}

	urls := make([]string, 0, len(data.AllowedUrls.Elements()))
	resp.Diagnostics.Append(data.AllowedUrls.ElementsAs(ctx, &urls, false)...)

	scopes := make([]string, 0, len(data.Scopes.Elements()))
	resp.Diagnostics.Append(data.Scopes.ElementsAs(ctx, &scopes, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createBody := tokenCreateBody{
		Note:        data.Note.ValueString(),
		Scopes:      scopes,
		AllowedUrls: urls,
	}

	bytedata, err := json.Marshal(createBody)

	if err != nil {
		resp.Diagnostics.AddError("Parsing Error", fmt.Sprintf("Unable to parse resquest, got error: %s", err))
		return
	}

	// If applicable, this is a great opportunity to initialize any necessary
	// provider client data and make a call using it.
	tflog.Debug(ctx, "creating token", map[string]any{"username": data.Username.ValueString()})

	httpReq, err := r.client.Post(ctx, fmt.Sprintf("tokens/v2/%s", url.PathEscape(data.Username.ValueString())), bytes.NewBuffer(bytedata))
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to create token for user %q, got error: %s", data.Username.ValueString(), err))
		return
	}
	defer func() {
		_ = httpReq.Body.Close()
	}()

	body, readerr := io.ReadAll(httpReq.Body)
	if readerr != nil {
		resp.Diagnostics.AddError("Read Error", fmt.Sprintf("Unable to read create token response for user %q, got error: %s", data.Username.ValueString(), readerr))
		return
	}

	var token tokenCreateBody

	decodeerr := json.Unmarshal(body, &token)
	if decodeerr != nil {
		resp.Diagnostics.AddError("Unmarshall Error", fmt.Sprintf("Unable to decode create token response for user %q (HTTP %d), got error: %s", data.Username.ValueString(), httpReq.StatusCode, decodeerr))
		return
	}

	if token.Id == nil || token.Token == nil {
		resp.Diagnostics.AddError("Unexpected API Response", "Mapbox returned a token without an id or value.")
		return
	}

	// For the purposes of this token code, hardcoding a response value to
	// save into the Terraform state.
	data.Id = types.StringValue(fmt.Sprintf("%s:%s", *token.Id, data.Username.ValueString()))
	data.TokenId = types.StringValue(*token.Id)
	data.Token = types.StringNull()
	if data.StoreToken.ValueBool() {
		data.Token = types.StringValue(*token.Token)
	}

	tflog.Debug(ctx, "created token", map[string]any{"token_id": *token.Id, "username": data.Username.ValueString()})

	// Save data into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	resp.Diagnostics.Append(resp.Identity.Set(ctx, TokenResourceIdentityModel{
		TokenId:  types.StringPointerValue(token.Id),
		Username: data.Username,
	})...)
}

func (r *TokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data TokenResourceModel

	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	id, userName, err := tokenId(data.Id.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ID", err.Error())
		return
	}

	if r.client == nil {
		resp.Diagnostics.AddError("Client Error", "Provider client is not configured")
		return
	}

	tflog.Debug(ctx, "reading token", map[string]any{"token_id": id, "username": userName})

	tokens, err := r.client.listTokens(ctx, userName)
	if err != nil {
		if isNotFound(err) {
			tflog.Warn(ctx, "token owner not found, removing token from state", map[string]any{"token_id": id, "username": userName})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to read token %q of user %q, got error: %s", id, userName, err))
		return
	}

	var token *tokenCreateBody

	for _, tk := range tokens {
		if tk.Id != nil && *tk.Id == id {
			token = tk
			break
		}
	}

	if token == nil {
		tflog.Warn(ctx, "token not found, removing from state", map[string]any{"token_id": id, "username": userName})
		resp.State.RemoveResource(ctx)
		return
	}

	data.Note = types.StringValue(token.Note)
	data.TokenId = types.StringValue(id)
	data.Username = types.StringValue(userName)

	// Imported resources have no store_token yet; match the schema default.
	if data.StoreToken.IsNull() {
		data.StoreToken = types.BoolValue(true)
	}

	// The list API never returns the value of secret (sk) tokens, keep the
	// value captured at creation.
	switch {
	case !data.StoreToken.ValueBool():
		data.Token = types.StringNull()
	case token.Token != nil:
		data.Token = types.StringPointerValue(token.Token)
	}

	if len(token.AllowedUrls) > 0 {
		allowedUrls, diags := types.SetValueFrom(ctx, types.StringType, token.AllowedUrls)
		resp.Diagnostics.Append(diags...)
		data.AllowedUrls = allowedUrls
	} else if len(data.AllowedUrls.Elements()) > 0 {
		data.AllowedUrls = types.SetNull(types.StringType)
	}

	scopes, diags := types.SetValueFrom(ctx, types.StringType, token.Scopes)
	resp.Diagnostics.Append(diags...)
	data.Scopes = scopes

	// Save updated data into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	resp.Diagnostics.Append(resp.Identity.Set(ctx, TokenResourceIdentityModel{
		TokenId:  types.StringValue(id),
		Username: types.StringValue(userName),
	})...)
}

func (r *TokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data TokenResourceModel

	// Read Terraform plan data into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	urls := make([]string, 0, len(data.AllowedUrls.Elements()))
	resp.Diagnostics.Append(data.AllowedUrls.ElementsAs(ctx, &urls, false)...)

	scopes := make([]string, 0, len(data.Scopes.Elements()))
	resp.Diagnostics.Append(data.Scopes.ElementsAs(ctx, &scopes, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createBody := tokenCreateBody{
		Note:        data.Note.ValueString(),
		Scopes:      scopes,
		AllowedUrls: urls,
	}

	bytedata, err := json.Marshal(createBody)

	if err != nil {
		resp.Diagnostics.AddError("Parsing Error", fmt.Sprintf("Unable to parse resquest, got error: %s", err))
		return
	}

	id, userName, err := tokenId(data.Id.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ID", err.Error())
		return
	}

	if r.client == nil {
		resp.Diagnostics.AddError("Client Error", "Provider client is not configured")
		return
	}

	if !data.StoreToken.ValueBool() {
		data.Token = types.StringNull()
	}
	data.TokenId = types.StringValue(id)

	tflog.Debug(ctx, "updating token", map[string]any{"token_id": id, "username": userName})

	updateResp, err := r.client.Patch(ctx, fmt.Sprintf("tokens/v2/%s/%s", url.PathEscape(userName), url.PathEscape(id)), bytes.NewBuffer(bytedata))
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to update token %q of user %q, got error: %s", id, userName, err))
		return
	}
	if updateResp != nil {
		defer func() {
			_ = updateResp.Body.Close()
		}()
	}

	// Save updated data into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	resp.Diagnostics.Append(resp.Identity.Set(ctx, TokenResourceIdentityModel{
		TokenId:  types.StringValue(id),
		Username: types.StringValue(userName),
	})...)
}

func (r *TokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data TokenResourceModel

	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	id, userName, err := tokenId(data.Id.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ID", err.Error())
		return
	}

	if r.client == nil {
		resp.Diagnostics.AddError("Client Error", "Provider client is not configured")
		return
	}

	tflog.Debug(ctx, "deleting token", map[string]any{"token_id": id, "username": userName})

	deleteResp, err := r.client.Delete(ctx, fmt.Sprintf("tokens/v2/%s/%s", url.PathEscape(userName), url.PathEscape(id)))
	if isNotFound(err) {
		tflog.Warn(ctx, "token already deleted", map[string]any{"token_id": id, "username": userName})
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to delete token %q of user %q, got error: %s", id, userName, err))
		return
	}
	if deleteResp != nil {
		defer func() {
			_ = deleteResp.Body.Close()
		}()
	}
}

func (r *TokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Import by identity ("token_id" + "username"), supported on Terraform 1.12+.
	if req.Identity != nil && req.ID == "" {
		var identity TokenResourceIdentityModel
		resp.Diagnostics.Append(req.Identity.Get(ctx, &identity)...)
		if resp.Diagnostics.HasError() {
			return
		}

		id := fmt.Sprintf("%s:%s", identity.TokenId.ValueString(), identity.Username.ValueString())
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
		return
	}

	// Import by ID string ("TOKEN-ID:USERNAME"). The following Read populates identity.
	if _, _, err := tokenId(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid Import ID", err.Error())
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func tokenId(id string) (string, string, error) {
	parts := strings.Split(id, ":")

	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("unexpected format of ID (%q), expected TOKEN-ID:USERNAME", id)
	}

	return parts[0], parts[1], nil
}

func isNotFound(err error) bool {
	var apiErr Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// listTokens returns all tokens of an account, following the pagination
// cursor in the Link header.
func (c *Client) listTokens(ctx context.Context, userName string) ([]*tokenCreateBody, error) {
	var all []*tokenCreateBody
	seen := map[string]bool{}
	start := ""

	for {
		endpoint := fmt.Sprintf("tokens/v2/%s?limit=100", url.PathEscape(userName))
		if start != "" {
			endpoint += "&start=" + url.QueryEscape(start)
		}

		httpResp, err := c.Get(ctx, endpoint)
		if err != nil {
			return nil, err
		}

		body, err := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read list tokens response for user %q: %w", userName, err)
		}

		var tokens []*tokenCreateBody
		if err := json.Unmarshal(body, &tokens); err != nil {
			return nil, fmt.Errorf("decode list tokens response for user %q (HTTP %d): %w", userName, httpResp.StatusCode, err)
		}
		all = append(all, tokens...)

		start = nextPageStart(httpResp.Header.Get("Link"))
		if start == "" || seen[start] {
			return all, nil
		}
		seen[start] = true
	}
}

// nextPageStart extracts the "start" query parameter of the rel="next" link.
func nextPageStart(linkHeader string) string {
	for _, link := range strings.Split(linkHeader, ",") {
		segments := strings.Split(link, ";")
		if len(segments) < 2 {
			continue
		}

		isNext := false
		for _, param := range segments[1:] {
			if rel := strings.ReplaceAll(strings.TrimSpace(param), " ", ""); rel == `rel="next"` || rel == "rel=next" {
				isNext = true
			}
		}
		if !isNext {
			continue
		}

		rawURL := strings.Trim(strings.TrimSpace(segments[0]), "<>")
		u, err := url.Parse(rawURL)
		if err != nil {
			return ""
		}
		return u.Query().Get("start")
	}

	return ""
}
