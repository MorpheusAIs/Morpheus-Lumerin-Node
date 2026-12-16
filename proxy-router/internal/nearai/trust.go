package nearai

import "context"

// trustedHosts returns what the hosts of a model may run. For now NEAR itself
// says so: the values come from the model's reports that this node fetches from
// NEAR directly. OHTTP already keeps a provider from changing the reports that
// come through it, so for now the comparison is a second barrier. It does not
// help against NEAR's gateway, should it ever be compromised.
//
// TODO: a trusted registry that does not depend on NEAR's gateway may replace
// this source one day. Then only this function changes: checkIdentity takes the
// list from wherever it comes.
func trustedHosts(ctx context.Context, upstream string) ([]identity, error) {
	api, err := directAPI()
	if err != nil {
		return nil, stepError("NEAR client", err)
	}
	fetched, err := modelReports(ctx, api, upstream)
	if err != nil {
		return nil, gatewayError("model reports", err)
	}
	hosts := make([]identity, 0, len(fetched.Attestations))
	for _, report := range fetched.Attestations {
		host, err := identityOf(report)
		if err != nil {
			return nil, stepError("trusted hosts", err)
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}
