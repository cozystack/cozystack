# External DNS

## Parameters

### Common parameters

| Name               | Description                                                                                                                                          | Type       | Value         |
| ------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------- | ---------- | ------------- |
| `provider`         | DNS provider name.                                                                                                                                   | `string`   | `{}`          |
| `domainFilters`    | List of domains this external-dns instance can manage. Each must be a DNS name such as `example.com`, optionally with a leading or trailing dot.     | `[]string` | `[]`          |
| `policy`           | How DNS records are synchronized.                                                                                                                    | `string`   | `upsert-only` |
| `extraArgs`        | Extra arguments for external-dns, each passed to it as written.                                                                                      | `[]string` | `[]`          |
| `gatewayAPI`       | Enable Gateway API HTTPRoute and TLSRoute as sources for DNS records. Has an effect only when the tenant has a Gateway, its own or an inherited one. | `bool`     | `false`       |
| `annotationPrefix` | Custom annotation prefix for external-dns (useful for running multiple instances): a DNS name followed by `/`, such as `dns.example.com/`.           | `string`   | `""`          |


### Cloudflare

| Name         | Description                      | Type     | Value                                                       |
| ------------ | -------------------------------- | -------- | ----------------------------------------------------------- |
| `cloudflare` | Cloudflare provider credentials. | `object` | `{"apiEmail":"","apiKey":"","apiToken":"","proxied":false}` |


### AWS

| Name  | Description                       | Type     | Value                                                               |
| ----- | --------------------------------- | -------- | ------------------------------------------------------------------- |
| `aws` | AWS Route53 provider credentials. | `object` | `{"accessKeyId":"","region":"","secretAccessKey":"","zoneType":""}` |


### Azure

| Name    | Description                     | Type     | Value                                                                                          |
| ------- | ------------------------------- | -------- | ---------------------------------------------------------------------------------------------- |
| `azure` | Azure DNS provider credentials. | `object` | `{"aadClientId":"","aadClientSecret":"","resourceGroup":"","subscriptionId":"","tenantId":""}` |


### Google

| Name     | Description                            | Type     | Value                                   |
| -------- | -------------------------------------- | -------- | --------------------------------------- |
| `google` | Google Cloud DNS provider credentials. | `object` | `{"project":"","serviceAccountKey":""}` |


### DigitalOcean

| Name           | Description                            | Type     | Value          |
| -------------- | -------------------------------------- | -------- | -------------- |
| `digitalocean` | DigitalOcean DNS provider credentials. | `object` | `{"token":""}` |


### Linode

| Name     | Description                      | Type     | Value          |
| -------- | -------------------------------- | -------- | -------------- |
| `linode` | Linode DNS provider credentials. | `object` | `{"token":""}` |


### OVH

| Name  | Description                   | Type     | Value                                                                         |
| ----- | ----------------------------- | -------- | ----------------------------------------------------------------------------- |
| `ovh` | OVH DNS provider credentials. | `object` | `{"applicationKey":"","applicationSecret":"","consumerKey":"","endpoint":""}` |


### Exoscale

| Name       | Description                        | Type     | Value                          |
| ---------- | ---------------------------------- | -------- | ------------------------------ |
| `exoscale` | Exoscale DNS provider credentials. | `object` | `{"apiKey":"","apiSecret":""}` |


### GoDaddy

| Name      | Description                       | Type     | Value                          |
| --------- | --------------------------------- | -------- | ------------------------------ |
| `godaddy` | GoDaddy DNS provider credentials. | `object` | `{"apiKey":"","apiSecret":""}` |


### Resources

| Name               | Description                                                                                              | Type       | Value     |
| ------------------ | -------------------------------------------------------------------------------------------------------- | ---------- | --------- |
| `resources`        | Explicit CPU and memory configuration. When omitted, the preset defined in `resourcesPreset` is applied. | `object`   | `{}`      |
| `resources.cpu`    | CPU available to each replica.                                                                           | `quantity` | `""`      |
| `resources.memory` | Memory (RAM) available to each replica.                                                                  | `quantity` | `""`      |
| `resourcesPreset`  | Default sizing preset used when `resources` is omitted.                                                  | `string`   | `t1.nano` |


### Scheduling parameters

| Name              | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Type     | Value |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------- | ----- |
| `schedulingClass` | Name of a SchedulingClass CR (cluster-scoped, group cozystack.io) used in place of the tenant's for this application's pods. A pod gets its class when it is created, so running pods keep theirs until they are recreated. Must be the tenant's own class or one listed in the tenant's `allowedSchedulingClasses`. Setting any other value is refused, and the pods of an application whose class is not, or no longer, in that list get the tenant's class. Empty means inherit from the tenant. | `string` | `""`  |

