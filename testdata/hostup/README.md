# Conformance test data

`make conformance` runs cert-manager's DNS-01 conformance suite against the real
Hostup API. The suite loads every manifest in this directory into a temporary API
server and passes `config.json` to the solver.

1. Create a Hostup API key with the `write:dns` scope, limited to a test zone.
2. Save it as `api-key.secret.yaml` here (ignored by git):

   ```yaml
   apiVersion: v1
   kind: Secret
   metadata:
     name: hostup-api-key
   type: Opaque
   stringData:
     api-key: sk_live_...
   ```

3. Run `TEST_ZONE_NAME=example.com. make conformance`.

The suite checks records through `TEST_DNS_SERVER` (default `1.1.1.1:53`).
