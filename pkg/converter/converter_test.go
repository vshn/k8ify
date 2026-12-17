package converter

import (
	"encoding/json"
	"testing"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/require"
	"github.com/vshn/k8ify/pkg/ir"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsapply "k8s.io/client-go/applyconfigurations/apps/v1"
)

func TestDeploymentApplyConfigurationAndSecretPatch(t *testing.T) {
	value := "sensitive"
	workload := ir.NewService("app", composeTypes.ServiceConfig{
		Name: "app",
		ContainerSpec: composeTypes.ContainerSpec{
			Image:       "example/app",
			Environment: composeTypes.MappingWithEquals{"PASSWORD": &value},
		},
	})
	deployment, secrets := composeServiceToDeployment(workload, "", nil, map[string]string{"app": "app"})
	PatchDeployments([]*appsapply.DeploymentApplyConfiguration{deployment}, []string{"example/app"}, secrets,
		map[string]string{"k8ify.restart-trigger": "test"})

	require.Len(t, secrets, 1)
	require.NotEmpty(t, deployment.Spec.Template.Annotations["k8ify.restart-trigger-config"])
	require.Equal(t, "test", deployment.Spec.Template.Annotations["k8ify.restart-trigger"])

	data, err := json.Marshal(deployment)
	require.NoError(t, err)
	var manifest map[string]any
	require.NoError(t, json.Unmarshal(data, &manifest))
	require.NotContains(t, manifest, "status")
	metadata := manifest["metadata"].(map[string]any)
	require.NotContains(t, metadata, "namespace")
	spec := manifest["spec"].(map[string]any)
	require.NotContains(t, spec, "replicas")
}

func TestProbeOmitsZeroOptionalFields(t *testing.T) {
	probe := composeServiceToProbe(map[string]string{
		"periodSeconds": "0", "timeoutSeconds": "0", "initialDelaySeconds": "0",
		"successThreshold": "0", "failureThreshold": "0",
	}, intstr.FromInt32(80))
	data, err := json.Marshal(probe)
	require.NoError(t, err)
	require.JSONEq(t, `{"tcpSocket":{"port":80}}`, string(data))
}
