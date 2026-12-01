package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
	"github.com/upbound/function-azresourcegraph/input/v1beta1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/function-sdk-go/errors"
	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/request"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/response"
)

// Round-robin counter for service principal selection
var servicePrincipalCounter uint64

const (
	// SubscriptionID defines the azure credentials key for subscription id
	SubscriptionID = "subscriptionId"
	// TenantID defines the azure credentials key for tenant id
	TenantID = "tenantId"
	// ClientID defines the azure credentials key for client id
	ClientID = "clientId"
	// ClientSecret defines the azure credentials key for client secret
	ClientSecret = "clientSecret"
	// WorkloadIdentityCredentialPath defines the azure credentials key for federated token file path
	WorkloadIdentityCredentialPath = "federatedTokenFile"
	// DefaultMaxResults is the default maximum number of rows written to the target (one Azure Resource Graph page)
	DefaultMaxResults = 1000
)

// AzureQueryInterface defines the methods required for querying Azure resources.
type AzureQueryInterface interface {
	azQuery(ctx context.Context, azureCreds interface{}, in *v1beta1.Input, log logging.Logger) (armresourcegraph.ClientResourcesResponse, error)
}

// Function returns whatever response you ask it to.
type Function struct {
	fnv1.UnimplementedFunctionRunnerServiceServer

	azureQuery AzureQueryInterface

	log logging.Logger
}

// RunFunction runs the Function.
func (f *Function) RunFunction(ctx context.Context, req *fnv1.RunFunctionRequest) (*fnv1.RunFunctionResponse, error) {
	f.log.Info("Running function", "tag", req.GetMeta().GetTag())

	rsp := response.To(req, response.DefaultTTL)

	// Ensure oxr to dxr gets propagated and we keep status around
	if err := f.propagateDesiredXR(req, rsp); err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}
	// Ensure the context is preserved
	f.preserveContext(req, rsp)

	// Parse input and get credentials
	in, azureCreds, err := f.parseInputAndCredentials(req, rsp)
	if err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}

	// Get query from reference if specified
	if err := f.resolveQuery(req, in, rsp); err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}

	// Get subscriptions from reference if specified
	if err := f.resolveSubscriptions(req, in, rsp); err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}

	// Check if query is empty
	if in.Query == "" {
		response.Warning(rsp, errors.New("Query is empty"))
		f.log.Info("WARNING: ", "query is empty", in.Query)
		return rsp, nil
	}

	// Check if target is valid
	if !f.isValidTarget(in.Target) {
		response.Fatal(rsp, errors.Errorf("Unrecognized target field: %s", in.Target))
		return rsp, nil
	}

	// Check if we should skip the query
	if f.shouldSkipQuery(req, in, rsp) {
		// Set success condition
		response.ConditionTrue(rsp, "FunctionSuccess", "Success").
			TargetCompositeAndClaim()
		return rsp, nil
	}

	// Execute the query
	results, err := f.executeQuery(ctx, azureCreds, in, rsp)
	if err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}

	// Process the results
	if err := f.processResults(req, in, results, rsp); err != nil {
		return rsp, nil //nolint:nilerr // errors are handled in rsp. We should not error main function and proceed with reconciliation
	}

	// Set success condition
	response.ConditionTrue(rsp, "FunctionSuccess", "Success").
		TargetCompositeAndClaim()

	return rsp, nil
}

// parseInputAndCredentials parses the input and gets the credentials.
func (f *Function) parseInputAndCredentials(req *fnv1.RunFunctionRequest, rsp *fnv1.RunFunctionResponse) (*v1beta1.Input, interface{}, error) {
	in := &v1beta1.Input{}
	if err := request.GetInput(req, in); err != nil {
		response.ConditionFalse(rsp, "FunctionSuccess", "InternalError").
			WithMessage("Something went wrong.").
			TargetCompositeAndClaim()

		response.Warning(rsp, errors.New("something went wrong")).
			TargetCompositeAndClaim()

		response.Fatal(rsp, errors.Wrapf(err, "cannot get Function input from %T", req))
		return nil, nil, err
	}

	if err := validateIdentity(in); err != nil {
		response.Fatal(rsp, err)
		return nil, nil, err
	}

	if in.MaxResults != nil && *in.MaxResults < 1 {
		err := errors.Errorf("maxResults must be at least 1, got %d", *in.MaxResults)
		response.Fatal(rsp, err)
		return nil, nil, err
	}

	azureCreds, err := getCreds(req)
	if err != nil {
		response.Fatal(rsp, err)
		return nil, nil, err
	}

	// Log credential format detection
	switch v := unwrapSingleEntry(azureCreds).(type) {
	case map[string]string:
		f.log.Info("Single service principal mode detected")
	case []map[string]string:
		f.log.Info("Multiple service principals mode detected", "servicePrincipalCount", len(v))
	default:
		err := errors.New("invalid credential format")
		response.Fatal(rsp, err)
		return nil, nil, err
	}

	if f.azureQuery == nil {
		f.azureQuery = &AzureQuery{}
	}

	return in, azureCreds, nil
}

// validateIdentity rejects unsupported identity types.
func validateIdentity(in *v1beta1.Input) error {
	if in.Identity == nil || in.Identity.Type == "" {
		return nil
	}
	switch in.Identity.Type {
	case v1beta1.IdentityTypeAzureServicePrincipalCredentials, v1beta1.IdentityTypeAzureWorkloadIdentityCredentials:
		return nil
	default:
		return errors.Errorf("unsupported identity.type %q: must be %s or %s", in.Identity.Type, v1beta1.IdentityTypeAzureServicePrincipalCredentials, v1beta1.IdentityTypeAzureWorkloadIdentityCredentials)
	}
}

// maxResults returns the configured row limit or the default.
func maxResults(in *v1beta1.Input) int {
	if in.MaxResults != nil {
		return *in.MaxResults
	}
	return DefaultMaxResults
}

// resolveQuery resolves the query from a reference if specified.
func (f *Function) resolveQuery(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) error {
	switch {
	case in.QueryRef == nil:
		return nil
	case strings.HasPrefix(*in.QueryRef, "status."):
		if err := f.getQueryFromStatus(req, in); err != nil {
			response.Fatal(rsp, err)
			return err
		}
	case strings.HasPrefix(*in.QueryRef, "context."):
		functionContext := req.GetContext().AsMap()
		if queryFromContext, ok := GetNestedKey(functionContext, strings.TrimPrefix(*in.QueryRef, "context.")); ok {
			in.Query = queryFromContext
		}
	default:
		response.Fatal(rsp, errors.Errorf("Unrecognized QueryRef field: %s", *in.QueryRef))
		return errors.New("unrecognized QueryRef field")
	}
	return nil
}

// resolveSubscriptions resolves the subscriptions from a reference if specified.
func (f *Function) resolveSubscriptions(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) error {
	if in.SubscriptionsRef == nil {
		return nil
	}

	var resolved bool
	switch {
	case strings.HasPrefix(*in.SubscriptionsRef, "status."):
		ok, err := f.getSubscriptionsFromStatus(req, in)
		if err != nil {
			response.Fatal(rsp, err)
			return err
		}
		resolved = ok
	case strings.HasPrefix(*in.SubscriptionsRef, "context."):
		functionContext := req.GetContext().AsMap()
		value, err := fieldpath.Pave(functionContext).GetValue(strings.TrimPrefix(*in.SubscriptionsRef, "context."))
		if err == nil {
			if subs, ok := toSubscriptionIDs(value); ok {
				in.Subscriptions = subs
				resolved = true
			}
		}
	default:
		response.Fatal(rsp, errors.Errorf("Unrecognized SubscriptionsRef field: %s", *in.SubscriptionsRef))
		return errors.New("unrecognized SubscriptionsRef field")
	}

	if !resolved {
		err := errors.Errorf("subscriptionsRef %q did not resolve to a non-empty list of subscription IDs, skipping query", *in.SubscriptionsRef)
		f.log.Info("WARNING: ", "subscriptionsRef unresolved", *in.SubscriptionsRef)
		response.Warning(rsp, err)
		return err
	}
	return nil
}

// toSubscriptionIDs converts a non-empty list of non-empty strings to subscription IDs.
func toSubscriptionIDs(value interface{}) ([]*string, bool) {
	arr, ok := value.([]interface{})
	if !ok || len(arr) == 0 {
		return nil, false
	}
	subs := make([]*string, len(arr))
	for i, sub := range arr {
		str, ok := sub.(string)
		if !ok || str == "" {
			return nil, false
		}
		subs[i] = to.Ptr(str)
	}
	return subs, true
}

// getXRAndStatus retrieves status and desired XR, handling initialization if needed
func (f *Function) getXRAndStatus(req *fnv1.RunFunctionRequest) (map[string]interface{}, *resource.Composite, error) {
	// Get both observed and desired XR
	oxr, err := request.GetObservedCompositeResource(req)
	if err != nil {
		return nil, nil, errors.Wrap(err, "cannot get observed composite resource")
	}

	dxr, err := request.GetDesiredCompositeResource(req)
	if err != nil {
		return nil, nil, errors.Wrap(err, "cannot get desired composite resource")
	}

	// Initialize dxr from oxr if needed
	if dxr.Resource.GetKind() == "" {
		dxr.Resource.SetAPIVersion(oxr.Resource.GetAPIVersion())
		dxr.Resource.SetKind(oxr.Resource.GetKind())
		dxr.Resource.SetName(oxr.Resource.GetName())
	}

	observed := make(map[string]interface{})
	if err := oxr.Resource.GetValueInto("status", &observed); err != nil {
		f.log.Debug("Cannot get status from Observed XR")
		observed = make(map[string]interface{})
	}

	// Desired status (pipeline changes) is overlaid on observed status
	desired := make(map[string]interface{})
	if dxr.Resource.GetKind() != "" {
		if err := dxr.Resource.GetValueInto("status", &desired); err != nil {
			f.log.Debug("Cannot get status from Desired XR or it's empty")
			desired = make(map[string]interface{})
		}
	}

	return mergeStatus(observed, desired), dxr, nil
}

// mergeStatus returns observed overlaid with desired; nested maps merge, other desired values win.
func mergeStatus(observed, desired map[string]interface{}) map[string]interface{} {
	merged := make(map[string]interface{}, len(observed)+len(desired))
	for k, v := range observed {
		merged[k] = v
	}
	for k, dv := range desired {
		dm, dok := dv.(map[string]interface{})
		om, ook := merged[k].(map[string]interface{})
		if dok && ook {
			merged[k] = mergeStatus(om, dm)
			continue
		}
		merged[k] = dv
	}
	return merged
}

// getQueryFromStatus gets query from the XR status
func (f *Function) getQueryFromStatus(req *fnv1.RunFunctionRequest, in *v1beta1.Input) error {
	xrStatus, _, err := f.getXRAndStatus(req)
	if err != nil {
		return err
	}

	if queryFromXRStatus, ok := GetNestedKey(xrStatus, strings.TrimPrefix(*in.QueryRef, "status.")); ok {
		in.Query = queryFromXRStatus
	}
	return nil
}

// getSubscriptionsFromStatus gets subscriptions from the XR status and reports whether they resolved
func (f *Function) getSubscriptionsFromStatus(req *fnv1.RunFunctionRequest, in *v1beta1.Input) (bool, error) {
	xrStatus, _, err := f.getXRAndStatus(req)
	if err != nil {
		return false, err
	}

	value, err := fieldpath.Pave(xrStatus).GetValue(strings.TrimPrefix(*in.SubscriptionsRef, "status."))
	if err != nil {
		return false, nil //nolint:nilerr // a missing path means unresolved, not a failure
	}
	subs, ok := toSubscriptionIDs(value)
	if !ok {
		return false, nil
	}
	in.Subscriptions = subs
	return true, nil
}

// checkStatusTargetHasData checks if the status target has data.
func (f *Function) checkStatusTargetHasData(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) bool {
	xrStatus, _, err := f.getXRAndStatus(req)
	if err != nil {
		response.Fatal(rsp, err)
		return true
	}

	statusField := strings.TrimPrefix(in.Target, "status.")
	if hasData, _ := targetHasData(xrStatus, statusField); hasData {
		f.log.Info("Target already has data, skipping query", "target", in.Target)
		response.ConditionTrue(rsp, "FunctionSkip", "SkippedQuery").
			WithMessage("Target already has data, skipped query to avoid throttling").
			TargetCompositeAndClaim()
		return true
	}
	return false
}

// executeQuery executes the query.
func (f *Function) executeQuery(ctx context.Context, azureCreds interface{}, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) (armresourcegraph.ClientResourcesResponse, error) {
	results, err := f.azureQuery.azQuery(ctx, azureCreds, in, f.log)
	if err != nil {
		response.Fatal(rsp, err)
		f.log.Info("FAILURE: ", "failure", fmt.Sprint(err))
		return armresourcegraph.ClientResourcesResponse{}, err
	}

	if rows, ok := results.Data.([]interface{}); ok {
		limit := maxResults(in)
		if len(rows) > limit || skipToken(results) != "" {
			trimmed := rows[:min(len(rows), limit)]
			results.Data = trimmed
			results.Count = to.Ptr(int64(len(trimmed)))
			err := errors.Errorf("Azure Resource Graph has more rows than maxResults (%d); only the first %d were written, raise maxResults to write more", limit, len(trimmed))
			response.Warning(rsp, err)
			f.log.Info("WARNING: ", "maxResults", fmt.Sprint(err))
		}
	}

	if isTruncated(results) {
		err := errors.New("Azure Resource Graph returned truncated results and not all rows were written; paging is not possible when the query uses limit, take or sample, or when all output columns are dynamic or null")
		response.Warning(rsp, err)
		f.log.Info("WARNING: ", "truncated", fmt.Sprint(err))
	}

	// Print the obtained query results
	f.log.Info("Query:", "query", in.Query)
	f.log.Info("Results:", "results", fmt.Sprint(results.Data))
	response.Normalf(rsp, "Query: %q", in.Query)

	return results, nil
}

// processResults processes the query results.
func (f *Function) processResults(req *fnv1.RunFunctionRequest, in *v1beta1.Input, results armresourcegraph.ClientResourcesResponse, rsp *fnv1.RunFunctionResponse) error {
	switch {
	case strings.HasPrefix(in.Target, "status."):
		err := f.putQueryResultToStatus(req, rsp, in, results)
		if err != nil {
			response.Fatal(rsp, err)
			return err
		}
	case strings.HasPrefix(in.Target, "context."):
		err := putQueryResultToContext(req, rsp, in, results, f)
		if err != nil {
			response.Fatal(rsp, err)
			return err
		}
	default:
		// This should never happen because we check for valid targets earlier
		response.Fatal(rsp, errors.Errorf("Unrecognized target field: %s", in.Target))
		return errors.New("unrecognized target field")
	}
	return nil
}

func getCreds(req *fnv1.RunFunctionRequest) (interface{}, error) {
	rawCreds := req.GetCredentials()

	credsData, ok := rawCreds["azure-creds"]
	if !ok {
		return nil, errors.New("failed to get azure-creds credentials")
	}

	credsJSON, ok := credsData.GetCredentialData().GetData()["credentials"]
	if !ok {
		return nil, errors.New("azure-creds credential has no \"credentials\" key")
	}

	// Try to parse as array of service principals first
	var servicePrincipals []map[string]string
	if err := json.Unmarshal(credsJSON, &servicePrincipals); err == nil && len(servicePrincipals) > 0 {
		return servicePrincipals, nil
	}

	// Fallback to single service principal format for backward compatibility
	var singleCred map[string]string
	if err := json.Unmarshal(credsJSON, &singleCred); err != nil {
		return nil, errors.Wrap(err, "cannot parse json credentials")
	}
	return singleCred, nil
}

// resourcesClient is the subset of the Azure Resource Graph client used by the function.
type resourcesClient interface {
	Resources(ctx context.Context, query armresourcegraph.QueryRequest, options *armresourcegraph.ClientResourcesOptions) (armresourcegraph.ClientResourcesResponse, error)
}

// AzureQuery is a concrete implementation of the AzureQueryInterface
// that interacts with Azure Resource Graph API.
type AzureQuery struct {
	// newClient overrides client creation, nil uses armresourcegraph.NewClient.
	newClient func(cred azcore.TokenCredential) (resourcesClient, error)
}

// buildClient creates a Resource Graph client for the given credential.
func (a *AzureQuery) buildClient(cred azcore.TokenCredential) (resourcesClient, error) {
	if a.newClient != nil {
		return a.newClient(cred)
	}
	return armresourcegraph.NewClient(cred, nil)
}

// handleSingleServicePrincipal handles the case of a single service principal
func (a *AzureQuery) handleSingleServicePrincipal(creds map[string]string, log logging.Logger) (map[string]string, []string, bool) {
	allSubscriptionIDs := []string{}

	// Extract subscription ID if present
	if subID, exists := creds[SubscriptionID]; exists && subID != "" {
		allSubscriptionIDs = append(allSubscriptionIDs, subID)
	}

	log.Debug("Single service principal mode")
	return creds, allSubscriptionIDs, false
}

// handleMultipleServicePrincipals handles the case of multiple service principals
func (a *AzureQuery) handleMultipleServicePrincipals(creds []map[string]string, log logging.Logger) (map[string]string, []string, bool, error) {
	if len(creds) == 0 {
		return nil, nil, false, errors.New("no Azure credentials provided")
	}

	// Use round-robin selection with uint64 to avoid overflow conversion issues
	index := atomic.AddUint64(&servicePrincipalCounter, 1) % uint64(len(creds))
	selectedCreds := creds[index]
	allSubscriptionIDs := []string{}

	// Extract subscription IDs from all service principals
	for _, cred := range creds {
		if subID, exists := cred[SubscriptionID]; exists && subID != "" {
			allSubscriptionIDs = append(allSubscriptionIDs, subID)
		}
	}

	log.Debug("Multiple service principals mode")
	return selectedCreds, allSubscriptionIDs, true, nil
}

// setupQueryRequest configures the query request with subscriptions and management groups
func (a *AzureQuery) setupQueryRequest(in *v1beta1.Input, allSubscriptionIDs []string, log logging.Logger) armresourcegraph.QueryRequest {
	queryRequest := armresourcegraph.QueryRequest{
		Query: to.Ptr(in.Query),
	}

	// Handle subscriptions in the following priority:
	// 1. Use Subscriptions field from Input if provided (from YAML composition)
	// 2. Otherwise use subscriptionIDs from credentials if available (subscriptionId is optional)
	// 3. If no subscriptions specified anywhere, the query will run against the tenant (all accessible subscriptions)
	switch {
	case len(in.Subscriptions) > 0:
		queryRequest.Subscriptions = in.Subscriptions
		log.Debug("Using subscriptions from input", "subscriptionCount", len(in.Subscriptions))
	case len(allSubscriptionIDs) > 0:
		// Convert string slice to []*string for the API
		subscriptionPtrs := make([]*string, len(allSubscriptionIDs))
		for i, subID := range allSubscriptionIDs {
			subscriptionPtrs[i] = to.Ptr(subID)
		}
		queryRequest.Subscriptions = subscriptionPtrs
		log.Debug("Using subscriptions from credentials", "subscriptionCount", len(allSubscriptionIDs))
	default:
		// No subscriptions specified in YAML or credentials - query will run against all accessible subscriptions in the tenant
		log.Debug("No subscriptions specified in YAML or credentials - query will run against all accessible subscriptions in the tenant")
	}

	if len(in.ManagementGroups) > 0 {
		queryRequest.ManagementGroups = in.ManagementGroups
	}

	return queryRequest
}

// unwrapSingleEntry returns the only entry of a one-entry credentials array, else creds unchanged.
func unwrapSingleEntry(creds interface{}) interface{} {
	if v, ok := creds.([]map[string]string); ok && len(v) == 1 {
		return v[0]
	}
	return creds
}

// resolveIdentityType returns the explicit identity type, else infers it from the credentials.
func resolveIdentityType(in *v1beta1.Input, creds interface{}) v1beta1.IdentityType {
	if in != nil && in.Identity != nil && in.Identity.Type != "" {
		return in.Identity.Type
	}
	if m, ok := creds.(map[string]string); ok && m[WorkloadIdentityCredentialPath] != "" && m[ClientSecret] == "" {
		return v1beta1.IdentityTypeAzureWorkloadIdentityCredentials
	}
	return v1beta1.IdentityTypeAzureServicePrincipalCredentials
}

// azQuery is a concrete implementation that interacts with Azure Resource Graph API.
func (a *AzureQuery) azQuery(ctx context.Context, azureCreds interface{}, in *v1beta1.Input, log logging.Logger) (results armresourcegraph.ClientResourcesResponse, err error) {
	var selectedCreds map[string]string
	var allSubscriptionIDs []string
	var client resourcesClient
	azureCreds = unwrapSingleEntry(azureCreds)
	identityType := resolveIdentityType(in, azureCreds)

	// Handle different credential formats and extract subscription IDs
	switch v := azureCreds.(type) {
	case map[string]string:
		selectedCreds, allSubscriptionIDs, _ = a.handleSingleServicePrincipal(v, log)
	case []map[string]string:
		if identityType == v1beta1.IdentityTypeAzureWorkloadIdentityCredentials {
			return armresourcegraph.ClientResourcesResponse{}, errors.New("invalid credential format: workload identity support only one credentials entry")
		}
		selectedCreds, allSubscriptionIDs, _, err = a.handleMultipleServicePrincipals(v, log)
		if err != nil {
			return armresourcegraph.ClientResourcesResponse{}, err
		}
	default:
		return armresourcegraph.ClientResourcesResponse{}, errors.New("invalid credential format")
	}

	switch identityType {
	case v1beta1.IdentityTypeAzureServicePrincipalCredentials:
		log.Info("Using authentication method", "identityType", v1beta1.IdentityTypeAzureServicePrincipalCredentials)
		client, err = a.initializeClientSecretProvider(selectedCreds, log)
		if err != nil {
			return armresourcegraph.ClientResourcesResponse{}, errors.Wrap(err, "failed to initialize service principal provider")
		}
	case v1beta1.IdentityTypeAzureWorkloadIdentityCredentials:
		log.Info("Using authentication method", "identityType", v1beta1.IdentityTypeAzureWorkloadIdentityCredentials)
		client, err = a.initializeWorkloadIdentityProvider(selectedCreds, log)
		if err != nil {
			return armresourcegraph.ClientResourcesResponse{}, errors.Wrap(err, "failed to initialize workload identity provider")
		}
	default:
		return armresourcegraph.ClientResourcesResponse{}, errors.Errorf("unsupported identity.type %q", identityType)
	}

	// Setup the query request
	queryRequest := a.setupQueryRequest(in, allSubscriptionIDs, log)

	// Create the query request, Run the query and get the results.
	return a.queryAllPages(ctx, client, queryRequest, maxResults(in), log)
}

// queryAllPages runs the query and follows SkipToken until all rows or maxRows are fetched.
func (a *AzureQuery) queryAllPages(ctx context.Context, client resourcesClient, req armresourcegraph.QueryRequest, maxRows int, log logging.Logger) (armresourcegraph.ClientResourcesResponse, error) { //nolint:gocyclo // paging stop conditions are kept in one loop
	first, err := client.Resources(ctx, req, nil)
	if err != nil {
		return armresourcegraph.ClientResourcesResponse{}, errors.Wrap(err, "failed to finish the request")
	}

	rows, ok := first.Data.([]interface{})
	if !ok {
		return first, nil
	}

	all := append([]interface{}{}, rows...)
	truncated := isTruncated(first)
	page := first
	next := ""
	for token := skipToken(page); token != ""; token = skipToken(page) {
		if len(all) >= maxRows {
			next = token
			break
		}
		if req.Options == nil {
			req.Options = &armresourcegraph.QueryRequestOptions{}
		}
		req.Options.SkipToken = to.Ptr(token)

		page, err = client.Resources(ctx, req, nil)
		if err != nil {
			return armresourcegraph.ClientResourcesResponse{}, errors.Wrap(err, "failed to finish the request")
		}
		pageRows, ok := page.Data.([]interface{})
		if !ok {
			log.Info("Non-array page data, stopping pagination")
			truncated = true
			break
		}
		all = append(all, pageRows...)
		truncated = truncated || isTruncated(page)
		if skipToken(page) == token {
			log.Info("Repeated SkipToken, stopping pagination")
			truncated = true
			break
		}
	}

	agg := aggregatePages(first, all, truncated)
	if next != "" {
		agg.SkipToken = to.Ptr(next)
	}
	return agg, nil
}

// aggregatePages returns the first page response carrying all rows.
func aggregatePages(first armresourcegraph.ClientResourcesResponse, rows []interface{}, truncated bool) armresourcegraph.ClientResourcesResponse {
	first.Data = rows
	first.Count = to.Ptr(int64(len(rows)))
	first.SkipToken = nil
	first.ResultTruncated = to.Ptr(armresourcegraph.ResultTruncatedFalse)
	if truncated {
		first.ResultTruncated = to.Ptr(armresourcegraph.ResultTruncatedTrue)
	}
	return first
}

// skipToken returns the page SkipToken or an empty string.
func skipToken(r armresourcegraph.ClientResourcesResponse) string {
	if r.SkipToken == nil {
		return ""
	}
	return *r.SkipToken
}

// isTruncated reports whether Azure flagged the page as truncated.
func isTruncated(r armresourcegraph.ClientResourcesResponse) bool {
	return r.ResultTruncated != nil && *r.ResultTruncated == armresourcegraph.ResultTruncatedTrue
}

func (a *AzureQuery) initializeWorkloadIdentityProvider(azureCreds map[string]string, log logging.Logger) (resourcesClient, error) {
	tokenFilePath := azureCreds[WorkloadIdentityCredentialPath]

	options := &azidentity.WorkloadIdentityCredentialOptions{
		TokenFilePath: tokenFilePath,
	}

	// Defaults to the value of the environment variable AZURE_TENANT_ID
	tenantID, found := azureCreds[TenantID]
	if found {
		options.TenantID = tenantID
	}

	// Defaults to the value of the environment variable AZURE_CLIENT_ID
	clientID, found := azureCreds[ClientID]
	if found {
		options.ClientID = clientID
	}

	// Create Azure credential
	log.Info("Initializing workload identity provider", "tokenFile", tokenFilePath)

	cred, err := azidentity.NewWorkloadIdentityCredential(options)
	if err != nil {
		return nil, errors.Wrap(err, "failed to obtain workloadidentity credentials")
	}

	// Create and authorize a ResourceGraph client
	client, err := a.buildClient(cred)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create client")
	}

	log.Debug("Selected service principal", "clientId", clientID)

	return client, nil
}

func (a *AzureQuery) initializeClientSecretProvider(azureCreds map[string]string, log logging.Logger) (resourcesClient, error) {
	tenantID := azureCreds[TenantID]
	clientID := azureCreds[ClientID]
	clientSecret := azureCreds[ClientSecret]

	// To configure DefaultAzureCredential to authenticate a user-assigned managed identity,
	// set the environment variable AZURE_CLIENT_ID to the identity's client ID.
	cred, err := azidentity.NewClientSecretCredential(tenantID, clientID, clientSecret, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to obtain clientsecret credentials")
	}

	// Create and authorize a ResourceGraph client
	client, err := a.buildClient(cred)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create client")
	}

	log.Debug("Selected service principal", "clientId", clientID)

	return client, nil
}

// ParseNestedKey enables the bracket and dot notation to key reference
func ParseNestedKey(key string) ([]string, error) {
	var parts []string
	// Regular expression to extract keys, supporting both dot and bracket notation
	regex := regexp.MustCompile(`\[([^\[\]]+)\]|([^.\[\]]+)`)
	matches := regex.FindAllStringSubmatch(key, -1)
	for _, match := range matches {
		if match[1] != "" {
			parts = append(parts, match[1]) // Bracket notation
		} else if match[2] != "" {
			parts = append(parts, match[2]) // Dot notation
		}
	}

	if len(parts) == 0 {
		return nil, errors.New("invalid key")
	}
	return parts, nil
}

// GetNestedKey retrieves a nested string value from a map using dot notation keys.
func GetNestedKey(context map[string]interface{}, key string) (string, bool) {
	parts, err := ParseNestedKey(key)
	if err != nil {
		return "", false
	}

	currentValue := interface{}(context)
	for _, k := range parts {
		// Check if the current value is a map
		if nestedMap, ok := currentValue.(map[string]interface{}); ok {
			// Get the next value in the nested map
			if nextValue, exists := nestedMap[k]; exists {
				currentValue = nextValue
			} else {
				return "", false
			}
		} else {
			return "", false
		}
	}

	// Convert the final value to a string
	if result, ok := currentValue.(string); ok {
		return result, true
	}
	return "", false
}

// SetNestedKey sets a value to a nested key from a map using dot notation keys.
func SetNestedKey(root map[string]interface{}, key string, value interface{}) error {
	parts, err := ParseNestedKey(key)
	if err != nil {
		return err
	}

	current := root
	for i, part := range parts {
		if i == len(parts)-1 {
			// Set the value at the final key
			current[part] = value
			return nil
		}

		// Traverse into nested maps or create them if they don't exist
		if next, exists := current[part]; exists {
			if nextMap, ok := next.(map[string]interface{}); ok {
				current = nextMap
			} else {
				return fmt.Errorf("key %q exists but is not a map", part)
			}
		} else {
			// Create a new map if the path doesn't exist
			newMap := make(map[string]interface{})
			current[part] = newMap
			current = newMap
		}
	}

	return nil
}

// putQueryResultToStatus processes the query results to status
func (f *Function) putQueryResultToStatus(req *fnv1.RunFunctionRequest, rsp *fnv1.RunFunctionResponse, in *v1beta1.Input, results armresourcegraph.ClientResourcesResponse) error {
	xrStatus, dxr, err := f.getXRAndStatus(req)
	if err != nil {
		return err
	}

	// Prepare the result data with timestamp if interval is configured
	resultData := results.Data
	if in.QueryIntervalMinutes != nil && *in.QueryIntervalMinutes > 0 {
		if dataArray, ok := resultData.([]interface{}); ok {
			// For array results (the intended structure), add lastQueryTime as special element
			timestampElement := map[string]interface{}{
				"lastQueryTime": time.Now().Format(time.RFC3339),
			}
			dataArray = append(dataArray, timestampElement)
			resultData = dataArray
			f.log.Debug("Added lastQueryTime element to array result", "target", in.Target, "queryIntervalMinutes", *in.QueryIntervalMinutes)
		} else if dataMap, ok := resultData.(map[string]interface{}); ok {
			// For map results (backwards compatibility), add lastQueryTime as field
			dataMap["lastQueryTime"] = time.Now().Format(time.RFC3339)
			f.log.Debug("Added lastQueryTime to map result", "target", in.Target, "queryIntervalMinutes", *in.QueryIntervalMinutes)
		} else {
			f.log.Debug("Result data is neither array nor map, cannot add lastQueryTime",
				"target", in.Target,
				"resultType", fmt.Sprintf("%T", resultData),
				"queryIntervalMinutes", *in.QueryIntervalMinutes)
		}
	}

	// Update the specific status field
	statusField := strings.TrimPrefix(in.Target, "status.")
	err = SetNestedKey(xrStatus, statusField, resultData)
	if err != nil {
		return errors.Wrapf(err, "cannot set status field %s to %v", statusField, resultData)
	}

	// Write the updated status field back into the composite resource
	if err := dxr.Resource.SetValue("status", xrStatus); err != nil {
		return errors.Wrap(err, "cannot write updated status back into composite resource")
	}

	// Save the updated desired composite resource
	if err := response.SetDesiredCompositeResource(rsp, dxr); err != nil {
		return errors.Wrapf(err, "cannot set desired composite resource in %T", rsp)
	}
	return nil
}

func putQueryResultToContext(req *fnv1.RunFunctionRequest, rsp *fnv1.RunFunctionResponse, in *v1beta1.Input, results armresourcegraph.ClientResourcesResponse, f *Function) error {

	contextField := strings.TrimPrefix(in.Target, "context.")
	data, err := structpb.NewValue(results.Data)
	if err != nil {
		return errors.Wrap(err, "cannot convert results data to structpb.Value")
	}

	// Convert existing context into a map[string]interface{}
	contextMap := req.GetContext().AsMap()

	err = SetNestedKey(contextMap, contextField, data.AsInterface())
	if err != nil {
		return errors.Wrap(err, "failed to update context key")
	}

	f.log.Debug("Updating Composition Pipeline Context", "key", contextField, "data", &results.Data)

	// Convert the updated context back into structpb.Struct
	updatedContext, err := structpb.NewStruct(contextMap)
	if err != nil {
		return errors.Wrap(err, "failed to serialize updated context")
	}

	// Set the updated context
	rsp.Context = updatedContext
	return nil
}

// hasNonMarkerElement reports whether the slice has an element other than the lastQueryTime marker.
func hasNonMarkerElement(slice []interface{}) bool {
	for _, el := range slice {
		if !isLastQueryTimeOnly(el) {
			return true
		}
	}
	return false
}

// isLastQueryTimeOnly reports whether v is a map holding only the lastQueryTime marker.
func isLastQueryTimeOnly(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok || len(m) != 1 {
		return false
	}
	_, ok = m["lastQueryTime"]
	return ok
}

// targetHasData checks if a target field already has data
func targetHasData(data map[string]interface{}, key string) (bool, error) {
	parts, err := ParseNestedKey(key)
	if err != nil {
		return false, err
	}

	currentValue := interface{}(data)
	for _, k := range parts {
		// Check if the current value is a map
		if nestedMap, ok := currentValue.(map[string]interface{}); ok {
			// Get the next value in the nested map
			if nextValue, exists := nestedMap[k]; exists {
				currentValue = nextValue
			} else {
				// Key doesn't exist, so no data
				return false, nil
			}
		} else {
			// Not a map, so can't traverse further
			return false, nil
		}
	}

	// If we've reached here, the key exists
	// Check if it has meaningful data (not nil and not empty)
	if currentValue == nil {
		return false, nil
	}

	// Check for empty maps, a map holding only lastQueryTime has no data
	if nestedMap, ok := currentValue.(map[string]interface{}); ok {
		return len(nestedMap) > 0 && !isLastQueryTimeOnly(nestedMap), nil
	}

	// Check for empty slices, ignoring the lastQueryTime marker element
	if slice, ok := currentValue.([]interface{}); ok {
		return hasNonMarkerElement(slice), nil
	}

	// For strings, check if empty
	if str, ok := currentValue.(string); ok {
		return str != "", nil
	}

	// For other types (numbers, booleans), consider them as having data
	return true, nil
}

// propagateDesiredXR ensures the desired XR is properly propagated without changing existing data
func (f *Function) propagateDesiredXR(req *fnv1.RunFunctionRequest, rsp *fnv1.RunFunctionResponse) error {
	xrStatus, dxr, err := f.getXRAndStatus(req)
	if err != nil {
		response.Fatal(rsp, err)
		return err
	}

	// Write any existing status back to dxr
	if len(xrStatus) > 0 {
		if err := dxr.Resource.SetValue("status", xrStatus); err != nil {
			f.log.Info("Error setting status in Desired XR", "error", err)
			return err
		}
	}

	// Save the desired XR in the response
	if err := response.SetDesiredCompositeResource(rsp, dxr); err != nil {
		response.Fatal(rsp, errors.Wrapf(err, "cannot set desired composite resource in %T", rsp))
		return err
	}

	f.log.Info("Successfully propagated Desired XR")
	return nil
}

// preserveContext ensures the context is preserved in the response
func (f *Function) preserveContext(req *fnv1.RunFunctionRequest, rsp *fnv1.RunFunctionResponse) {
	// Get the existing context from the request
	existingContext := req.GetContext()
	if existingContext != nil {
		// Copy the existing context to the response
		rsp.Context = existingContext
		f.log.Info("Preserved existing context in response")
	}
}

// isValidTarget checks if the target is valid
func (f *Function) isValidTarget(target string) bool {
	return strings.HasPrefix(target, "status.") || strings.HasPrefix(target, "context.")
}

// shouldSkipQuery checks if the query should be skipped.
func (f *Function) shouldSkipQuery(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) bool {
	// Check interval-based skipping first
	if f.shouldSkipQueryDueToInterval(req, in, rsp) {
		return true
	}

	// Determine if we should skip the query when target has data
	var shouldSkipQueryWhenTargetHasData = false // Default to false to ensure continuous reconciliation
	if in.SkipQueryWhenTargetHasData != nil {
		shouldSkipQueryWhenTargetHasData = *in.SkipQueryWhenTargetHasData
	}

	if !shouldSkipQueryWhenTargetHasData {
		return false
	}

	switch {
	case strings.HasPrefix(in.Target, "status."):
		return f.checkStatusTargetHasData(req, in, rsp)
	case strings.HasPrefix(in.Target, "context."):
		return f.checkContextTargetHasData(req, in, rsp)
	}

	return false
}

// shouldSkipQueryDueToInterval checks if the query should be skipped due to interval limits.
func (f *Function) shouldSkipQueryDueToInterval(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) bool {
	if in.QueryIntervalMinutes == nil || *in.QueryIntervalMinutes <= 0 {
		return false
	}

	// Only check intervals for status targets
	if !strings.HasPrefix(in.Target, "status.") {
		return false
	}

	targetData, err := f.getTargetData(req, in)
	if err != nil {
		return false
	}

	lastQueryTime, err := f.extractLastQueryTime(targetData)
	if err != nil {
		return false
	}

	return f.checkIntervalLimit(lastQueryTime, *in.QueryIntervalMinutes, in.Target, rsp)
}

// getTargetData retrieves the current target data from XR status
func (f *Function) getTargetData(req *fnv1.RunFunctionRequest, in *v1beta1.Input) (interface{}, error) {
	xrStatus, _, err := f.getXRAndStatus(req)
	if err != nil {
		f.log.Debug("Cannot get XR status for interval check", "error", err)
		return nil, err
	}

	statusField := strings.TrimPrefix(in.Target, "status.")
	parts, err := ParseNestedKey(statusField)
	if err != nil {
		return nil, err
	}

	currentValue := interface{}(xrStatus)
	for _, k := range parts {
		if nestedMap, ok := currentValue.(map[string]interface{}); ok {
			if nextValue, exists := nestedMap[k]; exists {
				currentValue = nextValue
			} else {
				return nil, errors.New("no existing data")
			}
		} else {
			return nil, errors.New("invalid nested structure")
		}
	}

	return currentValue, nil
}

// extractLastQueryTime extracts and parses the lastQueryTime from target data
func (f *Function) extractLastQueryTime(targetData interface{}) (time.Time, error) {
	// Handle array results (the intended structure) - look for special timestamp element
	if dataArray, ok := targetData.([]interface{}); ok {
		return f.extractLastQueryTimeFromArray(dataArray)
	}

	// Handle map results (backwards compatibility)
	if dataMap, ok := targetData.(map[string]interface{}); ok {
		return f.extractLastQueryTimeFromMap(dataMap)
	}

	return time.Time{}, errors.New("target data is neither array nor map")
}

// extractLastQueryTimeFromArray extracts lastQueryTime from array results
func (f *Function) extractLastQueryTimeFromArray(dataArray []interface{}) (time.Time, error) {
	// Look for the last element with lastQueryTime
	for i := len(dataArray) - 1; i >= 0; i-- {
		if element, ok := dataArray[i].(map[string]interface{}); ok {
			if lastQueryTimeStr, exists := element["lastQueryTime"]; exists {
				if lastQueryTimeString, ok := lastQueryTimeStr.(string); ok {
					lastQueryTime, err := time.Parse(time.RFC3339, lastQueryTimeString)
					if err != nil {
						f.log.Debug("Cannot parse lastQueryTime from array element", "error", err)
						return time.Time{}, err
					}
					return lastQueryTime, nil
				}
			}
		}
	}
	return time.Time{}, errors.New("no lastQueryTime element found in array")
}

// extractLastQueryTimeFromMap extracts lastQueryTime from map results
func (f *Function) extractLastQueryTimeFromMap(dataMap map[string]interface{}) (time.Time, error) {
	lastQueryTimeStr, exists := dataMap["lastQueryTime"]
	if !exists {
		return time.Time{}, errors.New("no lastQueryTime field")
	}

	lastQueryTimeString, ok := lastQueryTimeStr.(string)
	if !ok {
		return time.Time{}, errors.New("lastQueryTime is not a string")
	}

	lastQueryTime, err := time.Parse(time.RFC3339, lastQueryTimeString)
	if err != nil {
		f.log.Debug("Cannot parse lastQueryTime", "error", err)
		return time.Time{}, err
	}

	return lastQueryTime, nil
}

// checkIntervalLimit checks if the interval has elapsed and skips if needed
func (f *Function) checkIntervalLimit(lastQueryTime time.Time, intervalMinutes int, target string, rsp *fnv1.RunFunctionResponse) bool {
	now := time.Now()
	elapsed := now.Sub(lastQueryTime)
	intervalDuration := time.Duration(intervalMinutes) * time.Minute

	if elapsed < intervalDuration {
		f.log.Info("Skipping query due to interval limit",
			"target", target,
			"intervalMinutes", intervalMinutes,
			"elapsedMinutes", elapsed.Minutes())

		response.ConditionTrue(rsp, "FunctionSkip", "IntervalLimit").
			WithMessage(fmt.Sprintf("Query skipped due to interval limit (%d minutes)", intervalMinutes)).
			TargetCompositeAndClaim()
		return true
	}

	return false
}

// checkContextTargetHasData checks if the context target has data.
func (f *Function) checkContextTargetHasData(req *fnv1.RunFunctionRequest, in *v1beta1.Input, rsp *fnv1.RunFunctionResponse) bool {
	contextMap := req.GetContext().AsMap()
	contextField := strings.TrimPrefix(in.Target, "context.")
	if hasData, _ := targetHasData(contextMap, contextField); hasData {
		f.log.Info("Target already has data, skipping query", "target", in.Target)

		// Set success condition and return
		response.ConditionTrue(rsp, "FunctionSkip", "SkippedQuery").
			WithMessage("Target already has data, skipped query to avoid throttling").
			TargetCompositeAndClaim()
		return true
	}
	return false
}
