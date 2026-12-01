# function-azresourcegraph
[![CI](https://github.com/upbound/function-azresourcegraph/actions/workflows/ci.yml/badge.svg)](https://github.com/upbound/function-azresourcegraph/actions/workflows/ci.yml)

A function to query [Azure Resource Graph][azresourcegraph]

## Usage

See the [examples][examples] for a variety of practical and testable use cases demonstrating this Function.

Example pipeline step:

```yaml
  pipeline:
  - step: query-azresourcegraph
    functionRef:
      name: function-azresourcegraph
    input:
      apiVersion: azresourcegraph.fn.crossplane.io/v1alpha1
      kind: Input
      query: "Resources | project name, location, type, id| where type =~ 'Microsoft.Compute/virtualMachines' | order by name desc"
      target: "status.azResourceGraphQueryResult"
    credentials:
      - name: azure-creds
        source: Secret
        secretRef:
          namespace: upbound-system
          name: azure-account-creds
```

The function reads the credential named `azure-creds`. The Secret must hold the
credentials JSON (for a single service principal, the same JSON as the [Azure Official Provider][azop]) under the key
`credentials`. A Secret using another key (e.g. `creds`) is rejected with a fatal result.

Example XR status after e2e query:

```yaml
apiVersion: example.crossplane.io/v1
kind: XR
metadata:
...
status:
  azResourceGraphQueryResult:
  - id: /subscriptions/f403a412-959c-4214-8c4d-ad5598f149cc/resourceGroups/us-vm-zxqnj-s2jdb/providers/Microsoft.Compute/virtualMachines/us-vm-zxqnj-2h59v
    location: centralus
    name: us-vm-zxqnj-2h59v
    type: microsoft.compute/virtualmachines
  - id: /subscriptions/f403a412-959c-4214-8c4d-ad5598f149cc/resourceGroups/us-vm-lzbpt-tdv2h/providers/Microsoft.Compute/virtualMachines/us-vm-lzbpt-fgcds
    location: centralus
    name: us-vm-lzbpt-fgcds
    type: microsoft.compute/virtualmachines
```

By default the function writes at most 1000 rows (one Azure Resource Graph page) and emits a warning when more rows exist. Set `maxResults` to follow paging further; each page is one Azure Resource Graph call and counts against throttling limits. Results are written to the target as-is (plus the `lastQueryTime` element when `queryIntervalMinutes` is set), so keep them within Kubernetes object size limits, for example by projecting only the columns you need. If Azure Resource Graph reports truncated results that cannot be paged (the query uses limit, take or sample, or all output columns are dynamic or null), the function writes the rows it received and emits a warning.

### QueryRef

Rather than specifying a direct query string as shown in the example above,
the function allows referencing a query from any arbitrary field within the Context or Status.

#### Context Query Reference

* Simple context field reference
```yaml
      queryRef: "context.azResourceGraphQuery"
```

* Get data from Environment
```yaml
      queryRef: "context.[apiextensions.crossplane.io/environment].azResourceGraphQuery"
```

#### XR Status Query Reference

* Simple XR Status field reference
```yaml
      queryRef: "status.azResourceGraphQuery"
```

* Get data from nested field in XR status. Use brackets if key contains dots.
```yaml
      queryRef: "status.[fancy.key.with.dots].azResourceGraphQuery"
```

### Targets

Function supports publishing Query Results to different locations.

#### Context Target

* Simple Context field target
```yaml
      target: "context.azResourceGraphQueryResult"
```

* Put results into Environment key
```yaml
      target: "context.[apiextensions.crossplane.io/environment].azResourceGraphQuery"
```

#### XR Status Target

* Simple XR status field target
```yaml
      target: "status.azResourceGraphQueryResult"
```

* Put query results to nested field under XR status. Use brackets if key contains dots
```yaml
      target: "status.[fancy.key.with.dots].azResourceGraphQueryResult"
```

## Mitigating Azure API throttling

If you encounter Azure API throttling, you can reduce the number of queries
using the optional `skipQueryWhenTargetHasData` flag:

```yaml
  - step: query-azresourcegraph
    functionRef:
      name: function-azresourcegraph
    input:
      apiVersion: azresourcegraph.fn.crossplane.io/v1beta1
      kind: Input
      query: "Resources | project name, location, type, id| where type =~ 'Microsoft.Compute/virtualMachines' | order by name desc"
      target: "status.azResourceGraphQueryResult"
      skipQueryWhenTargetHasData: true # Optional: Set to true to skip query if target already contains data
```

Use this option carefully, as it may lead to stale query results over time.

## Explicit Subscriptions scope

It is possible to specify explicit subscriptions scope and override the one that
is coming from credentials

```yaml
      kind: Input
      query: "Resources | project name, location, type, id| where type =~ 'Microsoft.Compute/virtualMachines' | order by name desc"
      subscriptions:
        - 00000000-0000-0000-0000-000000000001
        - 00000000-0000-0000-0000-000000000002
      target: "status.azResourceGraphQueryResult"
```

There is also possible to use references from status and context.


```yaml
subscriptionsRef: status.subscriptions
```

```yaml
subscriptionsRef: "context.[apiextensions.crossplane.io/environment].subscriptions"
```

If `subscriptionsRef` does not resolve to a non-empty list of subscription IDs, the function emits a warning
and skips the query instead of falling back to the `subscriptions` field, the credentials or the tenant scope.

## Round-robin Service Principal Authentication

To further mitigate Azure ARM throttling, you can now use multiple service principals with automatic round-robin selection. This distributes load across multiple identities and reduces the likelihood of hitting rate limits.

### Multiple Service Principals

Configure multiple service principals in your credentials secret as a JSON array:

```yaml
credentials:
  - name: azure-creds
    source: Secret
    secretRef:
      namespace: upbound-system
      name: azure-account-creds
```

With the secret containing:

```json
[
  {
    "subscriptionId": "sub-id",
    "tenantId": "tenant-id",
    "clientId": "client-1",
    "clientSecret": "secret-1"
  },
  {
    "subscriptionId": "sub-id",
    "tenantId": "tenant-id",
    "clientId": "client-2",
    "clientSecret": "secret-2"
  }
]
```

### How Round-Robin Works

- Each reconciliation cycle automatically selects the next service principal
- Load is distributed evenly across all configured service principals
- The function cycles through: SP-0 → SP-1 → SP-2 → SP-0 → SP-1 → SP-2...
- Single service principal format is still supported for backward compatibility
- An array with one entry is treated as a single service principal and does not advance the round-robin counter

### Benefits

- **Prevents Throttling**: Distributes API calls across multiple service principals
- **Load Balancing**: Evenly distributes workload
- **Easy Scaling**: Add more service principals without code changes
- **Backward Compatible**: Existing single service principal configurations work unchanged

[azresourcegraph]: https://learn.microsoft.com/en-us/azure/governance/resource-graph/
[azop]: https://marketplace.upbound.io/providers/upbound/provider-family-azure/latest
[examples]: ./example

## Workload Identity Authentication
AKS cluster needs to have workload identity enabled.
The managed identity needs to have the Federated Identity Credential created: https://azure.github.io/azure-workload-identity/docs/topics/federated-identity-credential.html.

&#x26a0;&#xfe0f;
Does not support Multiple Service Principals with Round-Robin

### Credentials secret:
```yaml
apiVersion: v1
kind: Secret
metadata:
  name: azure-account-creds
  namespace: crossplane-system
type: Opaque
stringData:
  credentials: |
    {
      "clientId": "your-client-id",
      "tenantId": "your-tenant-id",
      "subscriptionId": "your-subscription-id",
      "federatedTokenFile": "/var/run/secrets/azure/tokens/azure-identity-token"
    }
```

* `clientId` is optional, defaults to `AZURE_CLIENT_ID` injected by Azure Workload Identity.
* `tenantId` is optional, defaults to `AZURE_TENANT_ID` injected by Azure Workload Identity.
* `subscriptionId` is optional, if both `subscriptionId` and Explicit Subscriptions scope are not defined it defaults to tenant-scope search.

#### Function
```yaml
apiVersion: pkg.crossplane.io/v1
kind: Function
metadata:
  name: upbound-function-azresourcegraph
spec:
  package: xpkg.upbound.io/upbound/function-azresourcegraph:v0.12.1
  runtimeConfigRef:
    apiVersion: pkg.crossplane.io/v1beta1
    kind: DeploymentRuntimeConfig
    name: upbound-function-azresourcegraph
```

#### DeploymentRuntimeConfig
```yaml
apiVersion: pkg.crossplane.io/v1beta1
kind: DeploymentRuntimeConfig
metadata:
  name: upbound-function-azresourcegraph
spec: 
  deploymentTemplate:
    spec:
      selector:
        matchLabels:
          azure.workload.identity/use: "true"
          pkg.crossplane.io/function: "upbound-function-azresourcegraph"
      template:
        metadata:
          labels:
            azure.workload.identity/use: "true"
            pkg.crossplane.io/function: "upbound-function-azresourcegraph"
        spec:
          containers:
          - name: package-runtime
            volumeMounts:
            - mountPath: /var/run/secrets/azure/tokens
              name: azure-identity-token
              readOnly: true
          serviceAccountName: "upbound-function-azresourcegraph"
          volumes:
          - name: azure-identity-token
            projected:
              sources:
              - serviceAccountToken:
                  audience: api://AzureADTokenExchange
                  expirationSeconds: 3600
                  path: azure-identity-token
  serviceAccountTemplate:
    metadata:
      annotations:
        azure.workload.identity/client-id: "your-client-id"
      name: "upbound-function-azresourcegraph"
```

## Using Different Credentials

Any other `identity.type` value is rejected with a fatal result.

### Using ServicePrincipal credentials

#### Explicitly
```yaml
apiVersion: azresourcegraph.fn.crossplane.io/v1beta1
kind: Input
identity:
  type: AzureServicePrincipalCredentials
```

#### Default
Used when `identity.type` is omitted and the credentials do not match the workload identity rule in [Choosing the identity type](#choosing-the-identity-type-when-identitytype-is-omitted).

```yaml
apiVersion: azresourcegraph.fn.crossplane.io/v1beta1
kind: Input
```

### Using Workload Identity Credentials
`identity.type` is optional when the credentials match the rule in [Choosing the identity type](#choosing-the-identity-type-when-identitytype-is-omitted).

```yaml
apiVersion: azresourcegraph.fn.crossplane.io/v1beta1
kind: Input
identity:
  type: AzureWorkloadIdentityCredentials
```

### Choosing the identity type when identity.type is omitted
When `identity` or `identity.type` is omitted, workload identity is used if the credentials JSON is a single object, or an array with exactly one entry, with a non-empty `federatedTokenFile` and no (or empty) `clientSecret`. Otherwise service principal is used, including arrays with more than one entry. An explicit `identity.type` always takes precedence. Inference and one-entry arrays are available in releases after v0.13.0; earlier releases default to service principal and need an explicit `identity.type` with a single-object credential for workload identity.
