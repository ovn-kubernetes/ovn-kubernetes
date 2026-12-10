# API Reference

## Packages
- [k8s.ovn.org/v1alpha1](#k8sovnorgv1alpha1)


## k8s.ovn.org/v1alpha1

Package v1alpha1 contains API Schema definitions for the IC peer v1alpha1 API
group.

### Resource Types
- [ICNodePeer](#icnodepeer)
- [ICNodePeerList](#icnodepeerlist)
- [ICPodPeer](#icpodpeer)
- [ICPodPeerList](#icpodpeerlist)



#### ICNodePeer



ICNodePeer carries the Node fields consumed by remote interconnect zones.



_Appears in:_
- [ICNodePeerList](#icnodepeerlist)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `k8s.ovn.org/v1alpha1` | | |
| `kind` _string_ | `ICNodePeer` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[ICNodePeerSpec](#icnodepeerspec)_ |  |  | Required: \{\} <br /> |


#### ICNodePeerList









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `k8s.ovn.org/v1alpha1` | | |
| `kind` _string_ | `ICNodePeerList` | | |
| `metadata` _[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#listmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `items` _[ICNodePeer](#icnodepeer) array_ |  |  |  |


#### ICNodePeerSpec







_Appears in:_
- [ICNodePeer](#icnodepeer)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `labels` _object (keys:string, values:string)_ |  |  | Optional: \{\} <br /> |
| `annotations` _object (keys:string, values:string)_ | Annotations retain their Node wire format, including network-keyed JSON values. |  | Optional: \{\} <br /> |
| `addresses` _[NodeAddress](#nodeaddress) array_ |  |  | Optional: \{\} <br /> |
| `ready` _[ConditionStatus](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#conditionstatus-v1-core)_ |  |  | Enum: [True False Unknown] <br />Optional: \{\} <br /> |
| `created` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta)_ | Created and Deleting are timestamps of the source Node. |  |  |
| `deleting` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta)_ |  |  | Optional: \{\} <br /> |


#### ICPodPeer



ICPodPeer describes a Pod to other interconnect zones.



_Appears in:_
- [ICPodPeerList](#icpodpeerlist)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `k8s.ovn.org/v1alpha1` | | |
| `kind` _string_ | `ICPodPeer` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[ICPodPeerSpec](#icpodpeerspec)_ |  |  |  |


#### ICPodPeerList









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `k8s.ovn.org/v1alpha1` | | |
| `kind` _string_ | `ICPodPeerList` | | |
| `metadata` _[ListMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#listmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `items` _[ICPodPeer](#icpodpeer) array_ |  |  |  |


#### ICPodPeerSpec







_Appears in:_
- [ICPodPeer](#icpodpeer)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `nodeName` _string_ | Empty until the Pod binds to a Node. |  | MaxLength: 253 <br /> |
| `created` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta)_ |  |  |  |
| `deleting` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta)_ |  |  | Optional: \{\} <br /> |
| `labels` _object (keys:string, values:string)_ |  |  | Optional: \{\} <br /> |
| `annotations` _object (keys:string, values:string)_ |  |  | Optional: \{\} <br /> |
| `hostNetwork` _boolean_ |  |  | Optional: \{\} <br /> |
| `runtimeClassName` _string_ |  |  | Optional: \{\} <br /> |
| `ports` _[NamedPort](#namedport) array_ |  |  | Optional: \{\} <br /> |
| `phase` _[PodPhase](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#podphase-v1-core)_ |  |  | Enum: [Pending Running Succeeded Failed Unknown] <br />Optional: \{\} <br /> |
| `podIP` _string_ |  |  | Optional: \{\} <br /> |
| `podIPs` _string array_ |  |  | MaxItems: 2 <br />Optional: \{\} <br /> |
| `hostIP` _string_ |  |  | Optional: \{\} <br /> |
| `conditions` _[PeerPodCondition](#peerpodcondition) array_ |  |  | Optional: \{\} <br /> |


#### NamedPort



NamedPort is a Pod port selectable by network policy.



_Appears in:_
- [ICPodPeerSpec](#icpodpeerspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 15 <br /> |
| `protocol` _[Protocol](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#protocol-v1-core)_ |  |  | Enum: [TCP UDP SCTP] <br /> |
| `port` _integer_ |  |  | Maximum: 65535 <br />Minimum: 1 <br /> |


#### NodeAddress



NodeAddress retains the address type used for host network policy and routing.



_Appears in:_
- [ICNodePeerSpec](#icnodepeerspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `type` _[NodeAddressType](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#nodeaddresstype-v1-core)_ |  |  |  |
| `address` _string_ |  |  |  |


#### PeerPodCondition







_Appears in:_
- [ICPodPeerSpec](#icpodpeerspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `type` _[PodConditionType](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#podconditiontype-v1-core)_ |  |  |  |
| `status` _[ConditionStatus](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#conditionstatus-v1-core)_ |  |  | Enum: [True False Unknown] <br /> |
| `lastTransitionTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.28/#time-v1-meta)_ |  |  | Optional: \{\} <br /> |
