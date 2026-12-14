package provider

import (
	"fmt"
	"strings"

	"github.com/basetenlabs/baseten-go/client"
	"github.com/basetenlabs/baseten-go/client/managementapi"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// volumeHostingValues are the accepted hosting values, in the order the
// descriptions list them.
var volumeHostingValues = []string{"baseten-cloud", "single-tenant", "self-hosted"}

// volumeHostingDescription documents hosting the same way on the resource and
// the data source.
var volumeHostingDescription = "Where the volume is stored: one of `" +
	strings.Join(volumeHostingValues, "`, `") + "`. The same name under two hostings is two different " +
	"volumes. Leave unset to let Baseten pick the organization's hosting, which only works when the " +
	"organization has exactly one."

// volumeHosting resolves the hosting attribute into what the transfer and the
// REST API each take. Unset resolves to empty and nil, which lets Baseten pick.
func volumeHosting(value types.String) (client.VolumeHosting, *managementapi.VolumeHosting, error) {
	if !modelIsSet(value) {
		return "", nil, nil
	}
	var transfer client.VolumeHosting
	var api managementapi.VolumeHosting
	switch value.ValueString() {
	case "baseten-cloud":
		transfer, api = client.VolumeHostingBasetenCloud, managementapi.VolumeHosting_BASETEN_CLOUD
	case "single-tenant":
		transfer, api = client.VolumeHostingSingleTenant, managementapi.VolumeHosting_SINGLE_TENANT
	case "self-hosted":
		transfer, api = client.VolumeHostingSelfHosted, managementapi.VolumeHosting_SELF_HOSTED
	default:
		return "", nil, fmt.Errorf("hosting %q is not one of %s", value.ValueString(),
			strings.Join(volumeHostingValues, ", "))
	}
	return transfer, &api, nil
}

// volumeRef is the unpinned ref to a volume, or to a tag of it when tag is set.
// Namespace and volume are folded to lowercase, as Baseten folds them.
func volumeRef(namespace, name, tag string) string {
	return client.VolumeRef{
		Namespace: strings.ToLower(namespace),
		Volume:    strings.ToLower(name),
		Tag:       tag,
	}.String()
}

// volumeVersionRef is the ref pinned to one version, from its digest as REST
// responses spell it, `b3:<hex>`.
func volumeVersionRef(namespace, name, digest string) string {
	return client.VolumeRef{
		Namespace: strings.ToLower(namespace),
		Volume:    strings.ToLower(name),
		Digest:    digest,
	}.String()
}
