# cert-manager webhook for Hostup

A [cert-manager](https://cert-manager.io) ACME DNS-01 solver for DNS zones hosted at
[Hostup](https://hostup.se). It lets cert-manager issue certificates that need DNS-01,
such as wildcard certificates, by creating and removing `_acme-challenge` TXT records
through the [Hostup API](https://developer.hostup.se).

## Install

Requires cert-manager 1.x in the cluster.

```sh
helm install cert-manager-webhook-hostup \
  oci://ghcr.io/antelund/charts/cert-manager-webhook-hostup \
  --namespace cert-manager
```

The chart registers the solver under the API group `acme.hostup.riling.se`
(`groupName` in [values.yaml](charts/cert-manager-webhook-hostup/values.yaml)).
Issuers refer to it by that group and the solver name `hostup`.

## Create an API key

In Hostup's [API Management](https://cloud.hostup.se/api-management), create a key:

- **Permissions:** `write:dns` (it includes `read:dns`). Nothing else.
- **DNS restriction:** only the zones you issue certificates for.
- **IP restriction and expiry:** optional. An expired key stops renewals, so track it.

Store it next to cert-manager. A ClusterIssuer reads Secrets from cert-manager's
cluster resource namespace (`cert-manager` by default); an Issuer reads them from its
own namespace.

```sh
kubectl -n cert-manager create secret generic hostup-api-key --from-literal=api-key=sk_live_...
```

The chart lets the webhook read Secrets in the namespaces listed in
`secretAccess.namespaces` (default `cert-manager`). Set `secretAccess.resourceNames`
to limit it to named Secrets.

## Configure an issuer

```yaml
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt
spec:
  acme:
    server: https://acme-v02.api.letsencrypt.org/directory
    privateKeySecretRef:
      name: letsencrypt-account
    solvers:
      - selector:
          dnsZones: [example.com]
        dns01:
          webhook:
            groupName: acme.hostup.riling.se
            solverName: hostup
            config:
              apiKeySecretRef:
                name: hostup-api-key
                key: api-key
```

Then request a certificate as usual, for example for `example.com` and `*.example.com`.
Test against Let's Encrypt staging first; it has much higher rate limits.

### Config reference

| Field | Required | Description |
| --- | --- | --- |
| `apiKeySecretRef.name`, `apiKeySecretRef.key` | yes | Secret and key holding the Hostup API key. |
| `zone` | no | Hostup zone that holds the challenge record. Defaults to the zone cert-manager resolved. Set it when `_acme-challenge` is delegated by CNAME to a zone at Hostup. |
| `ttl` | no | TTL of the challenge record in seconds, 60 to 86400. Default 60. |
| `baseURL` | no | API root. Default `https://cloud.hostup.se/api/v2`. For testing. |

### Self-check through public resolvers

Before asking the ACME server to validate, cert-manager checks that the TXT record is
visible. If the cluster's resolvers are slow to see changes, or cannot reach Hostup's
name servers reliably, point that check at public resolvers with these cert-manager
controller flags (Helm value `extraArgs`):

```yaml
extraArgs:
  - --dns01-recursive-nameservers-only
  - --dns01-recursive-nameservers=1.1.1.1:53,8.8.8.8:53
```

## Behaviour

- **Present** finds the zone, lists TXT records at the challenge name and creates the
  record unless one with the same value exists. Calling it again does nothing.
- **CleanUp** deletes only the record carrying its own challenge key, so a wildcard and
  its apex can be validated at the same time. Hostup answers `204` to a delete even when
  nothing was deleted, so CleanUp lists the records again and fails if the record is
  still there.
- **Rate limits:** Hostup allows 300 requests per key per 5 minutes. Requests answered
  with `429` are retried after `Retry-After` (capped at one minute), reads also after
  `502`/`503`. A `500` is not retried: an exhausted key limit answers `500` and asks
  clients to wait five minutes, which cert-manager's own back-off does.
- The API key is read from the Secret on every call, so a rotated key takes effect
  without restarting the webhook.

## Development

```sh
make test         # go vet and unit tests against an in-memory fake of the Hostup API
make chart-lint   # helm lint and template
make image        # container image (needs Docker with buildx)
```

`make conformance` runs cert-manager's DNS-01 conformance suite against the real Hostup
API and a test zone; see [testdata/hostup/README.md](testdata/hostup/README.md).

Releases are cut by pushing a `vX.Y.Z` tag. The release workflow publishes the image to
`ghcr.io/antelund/cert-manager-webhook-hostup:X.Y.Z` (amd64 and arm64) and the chart to
`oci://ghcr.io/antelund/charts/cert-manager-webhook-hostup`.

## Licence

Apache License 2.0. The chart and server wiring are derived from
[cert-manager/webhook-example](https://github.com/cert-manager/webhook-example).
This project is not affiliated with Hostup.
