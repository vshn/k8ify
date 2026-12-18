package converter

import (
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/sirupsen/logrus"
	"github.com/vshn/k8ify/pkg/ir"
	"github.com/vshn/k8ify/pkg/provider/networkpolicy"
	"github.com/vshn/k8ify/pkg/util"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsapply "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	metaapply "k8s.io/client-go/applyconfigurations/meta/v1"
	networkingapply "k8s.io/client-go/applyconfigurations/networking/v1"
	policyapply "k8s.io/client-go/applyconfigurations/policy/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

var (
	// magic string to indicate that what follows isn't a value but a reference to a secret
	SecretRefMagic = "ylkBUFN0o29yr4yLCTUZqzgIT6qCIbyj"

	// magic string to indicate that what follows isn't a value but a fieldRef
	FieldRefMagic = "VtF2ZSrJBKSEJCiUVkGCyUawAfGBCwou"
)

func composeServiceVolumesToK8s(
	refSlug string,
	mounts []composeTypes.ServiceVolumeConfig,
	projectVolumes map[string]*ir.Volume,
) (map[string]*coreapply.VolumeApplyConfiguration, []*coreapply.VolumeMountApplyConfiguration) {

	volumeMounts := []*coreapply.VolumeMountApplyConfiguration{}
	volumes := make(map[string]*coreapply.VolumeApplyConfiguration)

	for _, mount := range mounts {
		if mount.Type != "volume" {
			continue
		}
		name := util.Sanitize(mount.Source)

		volumeMounts = append(volumeMounts, coreapply.VolumeMount().WithMountPath(mount.Target).WithName(name))

		volume := projectVolumes[mount.Source]
		if volume.IsShared() {
			volumes[name] = coreapply.Volume().WithName(name).
				WithPersistentVolumeClaim(coreapply.PersistentVolumeClaimVolumeSource().WithClaimName(mount.Source + refSlug))
		}
	}
	return volumes, volumeMounts
}

func composeServiceTmpfsToK8s(
	container string,
	paths []string,
) (map[string]*coreapply.VolumeApplyConfiguration, []*coreapply.VolumeMountApplyConfiguration) {
	volumeMounts := []*coreapply.VolumeMountApplyConfiguration{}
	volumes := make(map[string]*coreapply.VolumeApplyConfiguration)

	for _, path := range paths {
		// MinLength of 3 because the most common use case is "/tmp", which results in a 3-letter-identifier
		name := fmt.Sprintf("%s-tmpfs-%s", container, util.SanitizeWithMinLength(path, 3))

		volumeMounts = append(volumeMounts, coreapply.VolumeMount().WithName(name).WithMountPath(path))
		volumes[name] = coreapply.Volume().WithName(name).WithEmptyDir(coreapply.EmptyDirVolumeSource())
	}

	return volumes, volumeMounts
}

func composeServicePortsToK8sServicePorts(workload *ir.ParentService) []*coreapply.ServicePortApplyConfiguration {
	ports := workload.GetPorts()
	// the single k8s service contains the ports of all parts
	for _, part := range workload.GetParts() {
		ports = append(ports, part.GetPorts()...)
	}
	return createServicePorts(ports)
}

func createServicePorts(ports []ir.PublishedPort) []*coreapply.ServicePortApplyConfiguration {
	var servicePorts []*coreapply.ServicePortApplyConfiguration
	for _, port := range ports {
		servicePorts = append(servicePorts, coreapply.ServicePort().WithName(fmt.Sprint(port.ServicePort)).
			WithPort(int32(port.ServicePort)).WithTargetPort(intstr.FromInt32(int32(port.ContainerPort))))
	}
	return servicePorts
}

func composeServicePortsToK8sContainerPorts(workload *ir.Service) []*coreapply.ContainerPortApplyConfiguration {
	containerPorts := []*coreapply.ContainerPortApplyConfiguration{}
	for _, port := range workload.AsCompose().Ports {
		containerPorts = append(containerPorts, coreapply.ContainerPort().WithContainerPort(int32(port.Target)))
	}
	return containerPorts
}

func isReference(value *string) bool {
	return value != nil && (strings.HasPrefix(*value, SecretRefMagic+":") || strings.HasPrefix(*value, FieldRefMagic+":"))
}

func composeServiceToSecret(workload *ir.Service, refSlug string, labels map[string]string) *coreapply.SecretApplyConfiguration {
	stringData := make(map[string]string)
	for key, value := range workload.AsCompose().Environment {
		if isReference(value) {
			// we've encountered a reference to another secret or a field ref
			// (starting with "$_secretRef_:" or "$_fieldRef_:" in the compose file),
			// ignore
			continue
		}
		if value == nil {
			stringData[key] = ""
		} else {
			stringData[key] = *value
		}
	}
	if len(stringData) == 0 {
		return nil
	}
	return (&coreapply.SecretApplyConfiguration{}).WithName(workload.Name + refSlug + "-env").WithKind("Secret").WithAPIVersion("v1").
		WithLabels(labels).
		WithAnnotations(util.Annotations(workload.Labels(), "Secret")).
		WithStringData(stringData)
}

func composeServiceToPullSecret(authConf string, name string, labels map[string]string) *coreapply.SecretApplyConfiguration {
	return (&coreapply.SecretApplyConfiguration{}).WithName(name + "-image-pull-secret").WithKind("Secret").WithAPIVersion("v1").
		WithType(core.SecretTypeDockerConfigJson).
		WithLabels(labels).
		WithAnnotations(util.Annotations(labels, "Secret")).
		WithStringData(map[string]string{".dockerconfigjson": authConf})
}

func composeServiceToDeployment(workload *ir.ParentService, refSlug string, projectVolumes map[string]*ir.Volume, labels map[string]string) (*appsapply.DeploymentApplyConfiguration, []*coreapply.SecretApplyConfiguration) {
	templateSpec, secrets := composeServiceToPodTemplate(
		workload,
		refSlug,
		projectVolumes,
		labels,
		util.ServiceAccountName(workload.AsCompose().Labels),
	)

	spec := appsapply.DeploymentSpec().
		WithStrategy(composeServiceToStrategy(workload.AsCompose())).
		WithTemplate(templateSpec).
		WithSelector(metaapply.LabelSelector().WithMatchLabels(labels))
	if replicas := composeServiceToReplicas(workload.AsCompose()); replicas != nil {
		spec.WithReplicas(*replicas)
	}
	return (&appsapply.DeploymentApplyConfiguration{}).WithName(workload.AsCompose().Name + refSlug).WithKind("Deployment").WithAPIVersion("apps/v1").
		WithLabels(labels).WithAnnotations(util.Annotations(workload.Labels(), "Deployment")).
		WithSpec(spec), secrets
}

func composeServiceToStrategy(composeService composeTypes.ServiceConfig) *appsapply.DeploymentStrategyApplyConfiguration {
	order := getUpdateOrder(composeService)
	var typ apps.DeploymentStrategyType

	switch order {
	case "start-first":
		typ = apps.RollingUpdateDeploymentStrategyType
	default:
		typ = apps.RecreateDeploymentStrategyType
	}

	return appsapply.DeploymentStrategy().WithType(typ)
}

func getUpdateOrder(composeService composeTypes.ServiceConfig) string {
	if composeService.Deploy == nil || composeService.Deploy.UpdateConfig == nil {
		return "stop-first"
	}
	return composeService.Deploy.UpdateConfig.Order
}

func composeServiceToStatefulSet(workload *ir.ParentService, refSlug string, projectVolumes map[string]*ir.Volume, volumeClaims []*coreapply.PersistentVolumeClaimApplyConfiguration, labels map[string]string) (*appsapply.StatefulSetApplyConfiguration, []*coreapply.SecretApplyConfiguration) {
	templateSpec, secrets := composeServiceToPodTemplate(
		workload,
		refSlug,
		projectVolumes,
		labels,
		util.ServiceAccountName(workload.AsCompose().Labels),
	)

	spec := appsapply.StatefulSetSpec().WithServiceName(workload.Name + refSlug).
		WithTemplate(templateSpec).
		WithSelector(metaapply.LabelSelector().WithMatchLabels(labels)).
		WithVolumeClaimTemplates(volumeClaims...)
	if replicas := composeServiceToReplicas(workload.AsCompose()); replicas != nil {
		spec.WithReplicas(*replicas)
	}
	return (&appsapply.StatefulSetApplyConfiguration{}).WithName(workload.AsCompose().Name + refSlug).WithKind("StatefulSet").WithAPIVersion("apps/v1").
		WithLabels(labels).WithAnnotations(util.Annotations(workload.Labels(), "StatefulSet")).
		WithSpec(spec), secrets
}

func composeServiceToReplicas(composeService composeTypes.ServiceConfig) *int32 {
	deploy := composeService.Deploy
	if deploy == nil || deploy.Replicas == nil {
		return nil
	}
	// deploy.Replicas is an Uint64, but if you have over 2'000'000'000
	// replicas, you might have different problems :)
	return ptr.To(int32(*deploy.Replicas))
}

func composeServiceToPodTemplate(
	workload *ir.ParentService,
	refSlug string,
	projectVolumes map[string]*ir.Volume,
	labels map[string]string,
	serviceAccountName string,
) (*coreapply.PodTemplateSpecApplyConfiguration, []*coreapply.SecretApplyConfiguration) {

	container, secret, volumes := composeServiceToContainer(workload, refSlug, projectVolumes, labels)
	containers := []*coreapply.ContainerApplyConfiguration{container}
	initContainers := composeServiceToInitContainers(container, workload)
	secrets := []*coreapply.SecretApplyConfiguration{}
	if secret != nil {
		secrets = append(secrets, secret)
	}
	imagePullSecretReference := []*coreapply.LocalObjectReferenceApplyConfiguration{}
	if util.ImagePullSecret(workload.AsCompose().Labels) != nil {
		imagePullSecret := composeServiceToPullSecret(
			*util.ImagePullSecret(workload.AsCompose().Labels),
			workload.Name+refSlug,
			labels)
		secrets = append(secrets, imagePullSecret)
		imagePullSecretReference = append(imagePullSecretReference, coreapply.LocalObjectReference().WithName(*imagePullSecret.Name))
	}
	for _, part := range workload.GetParts() {
		fakeParent := ir.ParentService{Service: *part}
		c, s, cvs := composeServiceToContainer(&fakeParent, refSlug, projectVolumes, labels)
		containers = append(containers, c)
		if s != nil {
			secrets = append(secrets, s)
		}
		if util.ImagePullSecret(part.AsCompose().Labels) != nil {
			imagePullSecret := composeServiceToPullSecret(
				*util.ImagePullSecret(part.AsCompose().Labels),
				part.Name+refSlug,
				labels)
			secrets = append(secrets, imagePullSecret)
			imagePullSecretReference = append(imagePullSecretReference, coreapply.LocalObjectReference().WithName(*imagePullSecret.Name))
		}
		maps.Copy(volumes, cvs)
	}

	// make sure the array is sorted to have deterministic output
	keys := make([]string, 0, len(volumes))
	for key := range volumes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	volumesArray := []*coreapply.VolumeApplyConfiguration{}
	for _, key := range keys {
		volumesArray = append(volumesArray, volumes[key])
	}

	enableServiceLinks := util.GetBoolean(workload.Labels(), "k8ify.enableServiceLinks")

	podSpec := coreapply.PodSpec().WithEnableServiceLinks(enableServiceLinks).
		WithImagePullSecrets(imagePullSecretReference...).WithInitContainers(initContainers...).
		WithContainers(containers...).WithRestartPolicy(core.RestartPolicyAlways).
		WithVolumes(volumesArray...).WithAffinity(composeServiceToAffinity(&workload.Service))
	if serviceAccountName != "" {
		podSpec.WithServiceAccountName(serviceAccountName)
	}
	return coreapply.PodTemplateSpec().WithLabels(labels).
		WithAnnotations(util.Annotations(workload.Labels(), "Pod")).WithSpec(podSpec), secrets
}

func composeServiceToAffinity(workload *ir.Service) *coreapply.AffinityApplyConfiguration {
	selector := metaapply.LabelSelector().WithMatchExpressions(
		metaapply.LabelSelectorRequirement().WithKey("k8ify.service").WithOperator(metav1.LabelSelectorOpIn).WithValues(workload.Name))
	term := coreapply.PodAffinityTerm().WithLabelSelector(selector).WithTopologyKey("kubernetes.io/hostname")
	return coreapply.Affinity().WithPodAntiAffinity(
		coreapply.PodAntiAffinity().WithRequiredDuringSchedulingIgnoredDuringExecution(term))
}

func composeServiceToContainer(
	workload *ir.ParentService,
	refSlug string,
	projectVolumes map[string]*ir.Volume,
	labels map[string]string,
) (*coreapply.ContainerApplyConfiguration, *coreapply.SecretApplyConfiguration, map[string]*coreapply.VolumeApplyConfiguration) {
	composeService := workload.AsCompose()

	volumes, volumeMounts := composeServiceVolumesToK8s(
		refSlug, workload.AsCompose().Volumes, projectVolumes,
	)
	emptyDirVolumes, emptyDirVolumeMounts := composeServiceTmpfsToK8s(composeService.Name, workload.AsCompose().Tmpfs)
	for k, v := range emptyDirVolumes {
		volumes[k] = v
	}
	volumeMounts = append(volumeMounts, emptyDirVolumeMounts...)

	livenessProbe, readinessProbe, startupProbe := composeServiceToProbes(&workload.Service)
	lifecycle := composeServiceToLifecycle(&workload.Service)
	containerPorts := composeServicePortsToK8sContainerPorts(&workload.Service)
	resources := composeServiceToResourceRequirements(composeService)
	secret := composeServiceToSecret(&workload.Service, refSlug, labels)
	envFrom := []*coreapply.EnvFromSourceApplyConfiguration{}
	if secret != nil {
		envFrom = append(envFrom, coreapply.EnvFromSource().WithSecretRef(coreapply.SecretEnvSource().WithName(*secret.Name)))
	}
	env := []*coreapply.EnvVarApplyConfiguration{}

	// We need to iterate over the Environment map in an ordered way, because otherwise the resulting secret references will have a non-deterministic order.
	// Hence we get the keys first and sort them.
	keys := make([]string, len(workload.AsCompose().Environment))
	i := 0
	for k := range workload.AsCompose().Environment {
		keys[i] = k
		i++
	}
	sort.Strings(keys)
	// Now iterate over the sorted keys
	for _, key := range keys {
		value := workload.AsCompose().Environment[key]
		if value != nil && strings.HasPrefix(*value, SecretRefMagic+":") {
			// we've encountered a reference to another secret (starting with "$_secretRef_:" in the compose file)
			refValue := (*value)[len(SecretRefMagic)+1:]
			refStrings := strings.SplitN(refValue, ":", 2)
			if len(refStrings) != 2 {
				logrus.Warnf("Secret reference '$_secretRef_:%s' has invalid format, should be '$_secretRef_:SECRETNAME:KEY'. Ignoring.", refValue)
				continue
			}
			env = append(env, coreapply.EnvVar().WithName(key).WithValueFrom(coreapply.EnvVarSource().
				WithSecretKeyRef(coreapply.SecretKeySelector().WithName(refStrings[0]).WithKey(refStrings[1]))))
		} else if value != nil && strings.HasPrefix(*value, FieldRefMagic+":") {
			// we've encountered a fieldRef
			refValue := (*value)[len(FieldRefMagic)+1:]
			if strings.Contains(refValue, ":") {
				logrus.Warnf("FieldRef '$_fieldRef_:%s' has invalid format, should be '$_fieldRef_:PATH'. Ignoring.", refValue)
				continue
			}
			env = append(env, coreapply.EnvVar().WithName(key).WithValueFrom(coreapply.EnvVarSource().
				WithFieldRef(coreapply.ObjectFieldSelector().WithFieldPath(refValue))))
		}
	}

	result := coreapply.Container().WithName(composeService.Name + refSlug).
		WithEnvFrom(envFrom...).WithEnv(env...).WithVolumeMounts(volumeMounts...).
		WithResources(resources).WithCommand(composeService.Entrypoint...).WithArgs(composeService.Command...).
		WithImagePullPolicy(core.PullAlways)
	if composeService.Image != "" {
		result.WithImage(composeService.Image)
	}
	result.WithPorts(containerPorts...)
	if lifecycle != nil {
		result.WithLifecycle(lifecycle)
	}
	if livenessProbe != nil {
		result.WithLivenessProbe(livenessProbe)
	}
	if readinessProbe != nil {
		result.WithReadinessProbe(readinessProbe)
	}
	if startupProbe != nil {
		result.WithStartupProbe(startupProbe)
	}
	return result, secret, volumes
}

func composeServiceToInitContainers(
	container *coreapply.ContainerApplyConfiguration,
	workload *ir.ParentService,
) []*coreapply.ContainerApplyConfiguration {
	var initContainers []*coreapply.ContainerApplyConfiguration
	for _, serviceHook := range workload.AsCompose().PreStart {
		image := ""
		if container.Image != nil {
			image = *container.Image
		}
		if serviceHook.Image != "" {
			image = serviceHook.Image
		}
		initContainer := coreapply.Container().WithName(fmt.Sprintf("%s-init-%d", *container.Name, len(initContainers))).
			WithResources(container.Resources).WithCommand(serviceHook.Command...).
			WithImagePullPolicy(core.PullAlways)
		if image != "" {
			initContainer.WithImage(image)
		}
		initContainer.EnvFrom = append(initContainer.EnvFrom, container.EnvFrom...)
		initContainer.Env = append(initContainer.Env, container.Env...)
		initContainer.VolumeMounts = append(initContainer.VolumeMounts, container.VolumeMounts...)
		initContainers = append(initContainers, initContainer)
	}
	return initContainers
}

func serviceSpecToService(refSlug string, workload *ir.Service, config PortConfig, ports []*coreapply.ServicePortApplyConfiguration, labels map[string]string) *coreapply.ServiceApplyConfiguration {
	serviceName := workload.Name + refSlug
	// We only add the port numbers to the service name if the ports are exposed directly. This is to ensure backwards compatibility with previous versions of k8ify and to keep things neat (not many people will need to expose ports directly).
	if config != (PortConfig{}) {
		for _, port := range ports {
			serviceName = fmt.Sprintf("%s-%d", serviceName, *port.Port)
		}
	}
	spec := coreapply.ServiceSpec().WithSelector(labels)
	if config.Type != "" {
		spec.WithType(config.Type)
	}
	if config.ExternalTrafficPolicy != "" {
		spec.WithExternalTrafficPolicy(config.ExternalTrafficPolicy)
	}
	if config.HealthCheckNodePort != 0 {
		spec.WithHealthCheckNodePort(config.HealthCheckNodePort)
	}
	spec.WithPorts(ports...)
	return (&coreapply.ServiceApplyConfiguration{}).WithName(serviceName).WithKind("Service").WithAPIVersion("v1").WithLabels(labels).
		WithAnnotations(util.Annotations(workload.Labels(), "Service")).WithSpec(spec)
}

// PortConfig only exists to be used as a map key (we can't use core.ServiceSpec)
type PortConfig struct {
	Type                  core.ServiceType
	ExternalTrafficPolicy core.ServiceExternalTrafficPolicy
	HealthCheckNodePort   int32
}

func serviceSpecIsUnexposedDefault(serviceSpec *coreapply.ServiceSpecApplyConfiguration) bool {
	return serviceSpec.Type == nil && serviceSpec.ExternalTrafficPolicy == nil && serviceSpec.HealthCheckNodePort == nil
}

func composeServiceToServices(refSlug string, workload *ir.Service, servicePorts []*coreapply.ServicePortApplyConfiguration, labels map[string]string) []*coreapply.ServiceApplyConfiguration {
	var services []*coreapply.ServiceApplyConfiguration
	serviceSpecs := map[PortConfig][]*coreapply.ServicePortApplyConfiguration{}

	for _, servicePort := range servicePorts {
		portConfig := PortConfig{
			Type:                  util.ServiceType(workload.Labels(), *servicePort.Port),
			ExternalTrafficPolicy: util.ServiceExternalTrafficPolicy(workload.Labels(), *servicePort.Port),
			HealthCheckNodePort:   util.ServiceHealthCheckNodePort(workload.Labels(), *servicePort.Port),
		}
		serviceSpecs[portConfig] = append(serviceSpecs[portConfig], servicePort)
	}

	for config, ports := range serviceSpecs {
		services = append(services, serviceSpecToService(refSlug, workload, config, ports, labels))
	}

	return services
}

func composeServiceToServiceMonitors(refSlug string, workload *ir.ParentService, servicePorts []*coreapply.ServicePortApplyConfiguration, labels map[string]string) ([]unstructured.Unstructured, []*coreapply.SecretApplyConfiguration) {
	if len(servicePorts) == 0 {
		return []unstructured.Unstructured{}, nil
	}
	config := ir.ServiceMonitorConfigPointer(workload.Labels())
	if config == nil {
		return []unstructured.Unstructured{}, nil
	}

	resourceName := workload.Name + refSlug
	endpoint, secrets := createServiceMonitorEndpoint(resourceName, servicePorts, config, workload.Labels())
	endpoints := []interface{}{endpoint}
	for _, part := range workload.GetParts() {
		partConfig := ir.ServiceMonitorConfigPointer(part.Labels())
		if partConfig != nil {
			partPorts := createServicePorts(part.GetPorts())
			monitorEndpoint, partSecrets := createServiceMonitorEndpoint(resourceName, partPorts, partConfig, part.Labels())
			endpoints = append(endpoints, monitorEndpoint)
			secrets = append(secrets, partSecrets...)
		}
	}
	for i := range secrets {
		secrets[i].WithLabels(labels)
	}
	return []unstructured.Unstructured{
		{
			Object: map[string]interface{}{
				"apiVersion": "monitoring.coreos.com/v1",
				"kind":       "ServiceMonitor",
				"metadata": map[string]interface{}{
					"name":   resourceName,
					"labels": labels,
				},
				"spec": map[string]interface{}{
					"endpoints":         endpoints,
					"namespaceSelector": map[string]interface{}{},
					"selector": map[string]interface{}{
						"matchLabels": labels,
					},
				},
			},
		},
	}, secrets
}

func createServiceMonitorEndpoint(name string, servicePorts []*coreapply.ServicePortApplyConfiguration, config *ir.ServiceMonitorConfig, labels map[string]string) (map[string]interface{}, []*coreapply.SecretApplyConfiguration) {
	endpoint := createEndpointConf(config, servicePorts)
	secretName := name + "-servicemonitor-" + endpoint["port"].(string)
	secret := (&coreapply.SecretApplyConfiguration{}).WithName(secretName).WithKind("Secret").WithAPIVersion("v1")
	secret.StringData = map[string]string{}

	basicAuth, basicAuthEntries := createBasicAuthForEndpoint(secretName, labels)
	if basicAuth != nil {
		endpoint["basicAuth"] = basicAuth
	}
	secret.StringData = util.AppendMap(secret.StringData, basicAuthEntries)

	tlsConfig, tlsConfigEntries := createTlsConfigForEndpoint(secretName, labels)
	if tlsConfig != nil {
		endpoint["tlsConfig"] = tlsConfig
	}
	secret.StringData = util.AppendMap(secret.StringData, tlsConfigEntries)

	var secretsList []*coreapply.SecretApplyConfiguration
	if len(secret.StringData) > 0 {
		secretsList = append(secretsList, secret)
	}

	return endpoint, secretsList
}

func createEndpointConf(config *ir.ServiceMonitorConfig, servicePorts []*coreapply.ServicePortApplyConfiguration) map[string]interface{} {
	endpoint := map[string]interface{}{
		"interval": "30s",
		"port":     *servicePorts[0].Name,
		"path":     "/actuator/metrics",
		"scheme":   "http",
	}
	if config.Interval != nil {
		endpoint["interval"] = *config.Interval
	}
	if config.Path != nil {
		endpoint["path"] = *config.Path
	}
	if config.Scheme != nil {
		endpoint["scheme"] = *config.Scheme
	}
	if config.EndpointName != nil {
		found := false
		for _, servicePort := range servicePorts {
			if *servicePort.Name == *config.EndpointName {
				endpoint["port"] = *servicePort.Name
				found = true
				break
			}
		}
		if !found {
			logrus.WithFields(logrus.Fields{
				"configuredPort": *config.EndpointName,
				"usedPort":       endpoint["port"],
			}).Warning("Port configuredPort not found, using usedPort.")
		}
	}
	return endpoint
}

func createBasicAuthForEndpoint(secretName string, labels map[string]string) (map[string]interface{}, map[string]string) {
	basicAuthConfig, _ := ir.ServiceMonitorBasicAuthConfigPointer(labels)
	if basicAuthConfig == nil {
		return nil, map[string]string{}
	}
	secretEntries := map[string]string{
		"username": basicAuthConfig.Username,
		"password": basicAuthConfig.Password,
	}
	basicAuth := map[string]interface{}{
		"username": secretKeySelector(secretName, "username"),
		"password": secretKeySelector(secretName, "password"),
	}
	return basicAuth, secretEntries
}

func createTlsConfigForEndpoint(secretName string, labels map[string]string) (map[string]interface{}, map[string]string) {
	labelTlsConfig, _ := ir.ServiceMonitorTlsConfigPointer(labels)
	if labelTlsConfig == nil {
		return nil, map[string]string{}
	}

	secretEntries := map[string]string{}
	tlsConfig := map[string]interface{}{}

	ca := map[string]interface{}{}
	if labelTlsConfig.Ca != nil {
		ca["secret"] = secretKeySelector(secretName, "ca")
		secretEntries["ca"] = *labelTlsConfig.Ca
	}
	tlsConfig["ca"] = ca

	cert := map[string]interface{}{}
	if labelTlsConfig.Cert != nil {
		cert["secret"] = secretKeySelector(secretName, "cert")
		secretEntries["cert"] = *labelTlsConfig.Cert
	}
	tlsConfig["cert"] = cert

	if labelTlsConfig.KeySecretValue != nil {
		tlsConfig["keySecret"] = secretKeySelector(secretName, "key")
		secretEntries["key"] = *labelTlsConfig.KeySecretValue
	}

	if labelTlsConfig.InsecureSkipVerify != nil {
		tlsConfig["insecureSkipVerify"] = *labelTlsConfig.InsecureSkipVerify
	}

	if labelTlsConfig.ServerName != nil {
		tlsConfig["serverName"] = *labelTlsConfig.ServerName
	}

	if labelTlsConfig.MinVersion != nil {
		tlsConfig["minVersion"] = *labelTlsConfig.MinVersion
	}

	if labelTlsConfig.MaxVersion != nil {
		tlsConfig["maxVersion"] = *labelTlsConfig.MaxVersion
	}

	return tlsConfig, secretEntries
}

func secretKeySelector(secretName string, secretKey string) map[string]interface{} {
	return map[string]interface{}{
		"key":  secretKey,
		"name": secretName,
	}
}

func composeServiceToIngress(workload *ir.ParentService, refSlug string, services []*coreapply.ServiceApplyConfiguration, labels map[string]string, targetCfg ir.TargetCfg) *networkingapply.IngressApplyConfiguration {
	var service *coreapply.ServiceApplyConfiguration
	for _, s := range services {
		if serviceSpecIsUnexposedDefault(s.Spec) {
			service = s
		}
	}
	if service == nil {
		return nil
	}

	workloads := []*ir.Service{&workload.Service}
	workloads = append(workloads, workload.GetParts()...)

	var ingressRules []*networkingapply.IngressRuleApplyConfiguration
	var ingressTLSs []*networkingapply.IngressTLSApplyConfiguration

	for _, w := range workloads {
		for i, port := range w.GetPorts() {
			// we expect the config to be in "k8ify.expose.PORT"
			configPrefix := fmt.Sprintf("k8ify.expose.%d", port.ServicePort)
			ingressConfig := util.SubConfig(w.Labels(), configPrefix, "host")
			if _, ok := ingressConfig["host"]; !ok && i == 0 {
				// for the first port we also accept config in "k8ify.expose"
				ingressConfig = util.SubConfig(w.Labels(), "k8ify.expose", "host")
			}

			if host, ok := ingressConfig["host"]; ok {
				backend := networkingapply.IngressBackend().WithService(
					networkingapply.IngressServiceBackend().WithName(*service.Name).
						WithPort(networkingapply.ServiceBackendPort().WithNumber(int32(port.ServicePort))))
				path := networkingapply.HTTPIngressPath().WithPathType(networking.PathTypePrefix).WithPath("/").WithBackend(backend)
				ingressRules = append(ingressRules, networkingapply.IngressRule().WithHost(host).
					WithHTTP(networkingapply.HTTPIngressRuleValue().WithPaths(path)))

				if targetCfg.IsSubdomainOfAppsDomain(host) {
					// special case: With an empty TLS configuration the ingress uses the cluster-wide apps domain wildcard certificate
					ingressTLSs = append(ingressTLSs, networkingapply.IngressTLS())
				} else {
					ingressTLSs = append(ingressTLSs, networkingapply.IngressTLS().WithHosts(host).WithSecretName(workload.Name+refSlug))
				}
			}
		}
	}

	if len(ingressRules) == 0 {
		return nil
	}

	return (&networkingapply.IngressApplyConfiguration{}).WithName(workload.Name + refSlug).WithKind("Ingress").WithAPIVersion("networking.k8s.io/v1").WithLabels(labels).
		WithAnnotations(util.Annotations(workload.Labels(), "Ingress")).
		WithSpec(networkingapply.IngressSpec().WithRules(ingressRules...).WithTLS(ingressTLSs...))
}

func composeServiceToProbe(config map[string]string, port intstr.IntOrString) *coreapply.ProbeApplyConfiguration {
	if enabledStr, ok := config["enabled"]; ok {
		if !util.IsTruthy(enabledStr) {
			return nil
		}
	}

	path := ""
	if pathStr, ok := config["path"]; ok {
		path = pathStr
	}

	scheme := core.URISchemeHTTP
	if schemeStr, ok := config["scheme"]; ok {
		if schemeStr == "HTTPS" || schemeStr == "https" {
			scheme = core.URISchemeHTTPS
		}
	}

	periodSeconds := util.ConfigGetInt32(config, "periodSeconds", 30)
	timeoutSeconds := util.ConfigGetInt32(config, "timeoutSeconds", 60)
	initialDelaySeconds := util.ConfigGetInt32(config, "initialDelaySeconds", 0)
	successThreshold := util.ConfigGetInt32(config, "successThreshold", 1)
	failureThreshold := util.ConfigGetInt32(config, "failureThreshold", 3)

	probe := coreapply.Probe()
	if periodSeconds != 0 {
		probe.WithPeriodSeconds(periodSeconds)
	}
	if timeoutSeconds != 0 {
		probe.WithTimeoutSeconds(timeoutSeconds)
	}
	if successThreshold != 0 {
		probe.WithSuccessThreshold(successThreshold)
	}
	if failureThreshold != 0 {
		probe.WithFailureThreshold(failureThreshold)
	}
	if initialDelaySeconds != 0 {
		probe.WithInitialDelaySeconds(initialDelaySeconds)
	}
	if path == "" {
		probe.WithTCPSocket(coreapply.TCPSocketAction().WithPort(port))
	} else {
		probe.WithHTTPGet(coreapply.HTTPGetAction().WithPath(path).WithPort(port).WithScheme(scheme))
	}
	return probe
}

func composeServiceToProbes(workload *ir.Service) (*coreapply.ProbeApplyConfiguration, *coreapply.ProbeApplyConfiguration, *coreapply.ProbeApplyConfiguration) {
	composeService := workload.AsCompose()
	if len(composeService.Ports) == 0 {
		return nil, nil, nil
	}
	port := intstr.IntOrString{IntVal: int32(composeService.Ports[0].Target)}
	livenessConfig := util.SubConfig(composeService.Labels, "k8ify.liveness", "path")
	readinessConfig := util.SubConfig(composeService.Labels, "k8ify.readiness", "path")
	startupConfig := util.SubConfig(composeService.Labels, "k8ify.startup", "path")

	// Protect application from overly eager livenessProbe during startup while keeping the startup fast.
	// By default the startupProbe is the same as the livenessProbe except for periodSeconds and failureThreshold
	for k, v := range livenessConfig {
		if _, ok := startupConfig[k]; !ok {
			startupConfig[k] = v
		}
	}
	if _, ok := startupConfig["periodSeconds"]; !ok {
		startupConfig["periodSeconds"] = "10"
	}
	if _, ok := startupConfig["failureThreshold"]; !ok {
		startupConfig["failureThreshold"] = "30" // will try for a total of 300s
	}

	// By default the readinessProbe is disabled.
	if len(readinessConfig) == 0 {
		readinessConfig["enabled"] = "false"
	}

	livenessProbe := composeServiceToProbe(livenessConfig, port)
	readinessProbe := composeServiceToProbe(readinessConfig, port)
	startupProbe := composeServiceToProbe(startupConfig, port)
	return livenessProbe, readinessProbe, startupProbe
}

func composeServiceToLifecycle(workload *ir.Service) *coreapply.LifecycleApplyConfiguration {
	composeService := workload.AsCompose()
	if len(composeService.PreStop) == 0 {
		return nil
	}
	if len(composeService.PreStop) > 1 {
		return nil
	}

	cmd := composeService.PreStop[0]

	return coreapply.Lifecycle().WithPreStop(coreapply.LifecycleHandler().
		WithExec(coreapply.ExecAction().WithCommand(cmd.Command...)))
}

func composeServiceToResourceRequirements(composeService composeTypes.ServiceConfig) *coreapply.ResourceRequirementsApplyConfiguration {
	requestsMap := core.ResourceList{}
	limitsMap := core.ResourceList{}

	if composeService.Deploy != nil {
		if composeService.Deploy.Resources.Reservations != nil {
			// NanoCPU appears to be a misnomer, it's actually a float indicating the number of CPU cores, nothing 'nano'
			cpuRequest := composeService.Deploy.Resources.Reservations.NanoCPUs.Value()
			if cpuRequest > 0 {
				requestsMap["cpu"] = resource.MustParse(fmt.Sprintf("%f", cpuRequest))
				limitsMap["cpu"] = resource.MustParse(fmt.Sprintf("%f", cpuRequest*10.0))
			}
			memRequest := composeService.Deploy.Resources.Reservations.MemoryBytes
			if memRequest > 0 {
				requestsMap["memory"] = resource.MustParse(fmt.Sprintf("%dMi", memRequest/1024/1024))
				limitsMap["memory"] = resource.MustParse(fmt.Sprintf("%dMi", memRequest/1024/1024))
			}
		}
		if composeService.Deploy.Resources.Limits != nil {
			// If there are explicit limits configured we ignore the defaults calculated from the requests
			limitsMap = core.ResourceList{}
			cpuLimit := composeService.Deploy.Resources.Limits.NanoCPUs.Value()
			if cpuLimit > 0 {
				limitsMap["cpu"] = resource.MustParse(fmt.Sprintf("%f", cpuLimit))
			}
			memLimit := composeService.Deploy.Resources.Limits.MemoryBytes
			if memLimit > 0 {
				limitsMap["memory"] = resource.MustParse(fmt.Sprintf("%dMi", memLimit/1024/1024))
			}
		}
	}

	resources := coreapply.ResourceRequirements()
	if len(requestsMap) > 0 {
		resources.WithRequests(requestsMap)
	}
	if len(limitsMap) > 0 {
		resources.WithLimits(limitsMap)
	}
	return resources
}

func toRefSlug(ref string, resource WithLabels) string {
	if ref == "" || util.IsSingleton(resource.Labels()) {
		return ""
	}

	return ref
}

type WithLabels interface {
	Labels() map[string]string
}

func CallExternalConverter(resourceName string, options map[string]string) (unstructured.Unstructured, error) {
	args := []string{resourceName}
	for k, v := range options {
		if k != "cmd" {
			args = append(args, "--"+k, v)
		}
	}
	cmd := exec.Command(options["cmd"], args...)
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		for _, line := range strings.Split(string(output), "\n") {
			logrus.Error(line)
		}
		return unstructured.Unstructured{}, fmt.Errorf("could not convert service '%s' using command '%s': %w", resourceName, options["cmd"], err)
	}
	otherResource := unstructured.Unstructured{}
	err = yaml.Unmarshal(output, &otherResource)
	if err != nil {
		return unstructured.Unstructured{}, fmt.Errorf("could not convert service '%s' using command '%s': %w", resourceName, options["cmd"], err)
	}
	return otherResource, nil
}

func ComposeServiceToK8s(ref string, workload *ir.ParentService, projectVolumes map[string]*ir.Volume, targetCfg ir.TargetCfg) Objects {
	refSlug := toRefSlug(util.SanitizeWithMinLength(ref, 4), workload)
	labels := make(map[string]string)
	labels["k8ify.service"] = workload.Name
	if refSlug != "" {
		labels["k8ify.ref-slug"] = refSlug
		refSlug = "-" + refSlug
	}

	objects := Objects{}

	if util.Converter(workload.Labels()) != nil {
		otherResource, err := CallExternalConverter(workload.Name+refSlug, util.SubConfig(workload.Labels(), "k8ify.converter", "cmd"))
		if err != nil {
			log.Fatal(err)
		}
		if otherResource.GetLabels() == nil {
			otherResource.SetLabels(labels)
		} else {
			for k, v := range labels {
				otherResource.GetLabels()[k] = v
			}
		}
		annotations := util.Annotations(workload.Labels(), otherResource.GetKind())
		if otherResource.GetAnnotations() == nil {
			otherResource.SetAnnotations(annotations)
		} else {
			for k, v := range annotations {
				otherResource.GetAnnotations()[k] = v
			}
		}
		objects.Others = append([]unstructured.Unstructured{}, otherResource)
		return objects
	}

	servicePorts := composeServicePortsToK8sServicePorts(workload)
	objects.Services = composeServiceToServices(refSlug, &workload.Service, servicePorts, labels)
	objects.CiliumNetworkPolicies = append(objects.CiliumNetworkPolicies, networkpolicy.CreateNetworkPoliciesForExposedPorts(targetCfg, refSlug, workload, labels, servicePorts)...)
	serviceMonitors, serviceMonitorSecrets := composeServiceToServiceMonitors(refSlug, workload, servicePorts, labels)
	objects.ServiceMonitors = serviceMonitors
	objects.Secrets = append(objects.Secrets, serviceMonitorSecrets...)

	// Find volumes used by this service and all its parts
	rwoVolumes, rwxVolumes := workload.Volumes(projectVolumes)
	for _, part := range workload.GetParts() {
		rwoV, rwxV := part.Volumes(projectVolumes)
		maps.Copy(rwoVolumes, rwoV)
		maps.Copy(rwxVolumes, rwxV)
	}

	// All shared (rwx) volumes used by the service, no matter if the service is a StatefulSet or a Deployment, must be
	// turned into PersistentVolumeClaims. Note that since these volumes are shared, the same PersistentVolumeClaim might
	// be generated by multiple compose services. Objects.Append() takes care of deduplication.
	pvcs := []*coreapply.PersistentVolumeClaimApplyConfiguration{}
	for _, vol := range rwxVolumes {
		pvcs = append(pvcs, ComposeSharedVolumeToK8s(ref, vol))
	}
	sortPersistentVolumeClaims(pvcs)
	objects.PersistentVolumeClaims = pvcs

	if len(rwoVolumes) > 0 {
		// rwo volumes mean that we can only have one instance of the service, hence StatefulSet is the right choice.
		// Technically we might have multiple instances with a StatefulSet but then every instance gets its own volume,
		// ensuring that each volume remains rwo
		pvcs := []*coreapply.PersistentVolumeClaimApplyConfiguration{}
		for _, vol := range rwoVolumes {
			pvcs = append(pvcs, composeVolumeToPvc(vol.Name, labels, vol))
		}
		sortPersistentVolumeClaims(pvcs)

		statefulset, secrets := composeServiceToStatefulSet(
			workload,
			refSlug,
			projectVolumes,
			pvcs,
			labels,
		)
		objects.StatefulSets = []*appsapply.StatefulSetApplyConfiguration{statefulset}
		objects.Secrets = append(objects.Secrets, secrets...)
	} else {
		deployment, secrets := composeServiceToDeployment(
			workload,
			refSlug,
			projectVolumes,
			labels,
		)
		objects.Deployments = []*appsapply.DeploymentApplyConfiguration{deployment}
		objects.Secrets = append(objects.Secrets, secrets...)
	}

	podDisruptionBudget := composeServiceToPodDisruptionBudget(&workload.Service, refSlug, labels)
	if podDisruptionBudget != nil {
		objects.PodDisruptionBudgets = []*policyapply.PodDisruptionBudgetApplyConfiguration{podDisruptionBudget}
	}

	ingress := composeServiceToIngress(workload, refSlug, objects.Services, labels, targetCfg)
	if ingress != nil {
		objects.Ingresses = []*networkingapply.IngressApplyConfiguration{ingress}
	}

	return objects
}

func ComposeSharedVolumeToK8s(ref string, volume *ir.Volume) *coreapply.PersistentVolumeClaimApplyConfiguration {
	refSlug := toRefSlug(util.SanitizeWithMinLength(ref, 4), volume)
	labels := make(map[string]string)
	labels["k8ify.volume"] = volume.Name
	if refSlug != "" {
		labels["k8ify.ref-slug"] = refSlug
		refSlug = "-" + refSlug
	}
	name := volume.Name + refSlug
	pvc := composeVolumeToPvc(name, labels, volume)

	return pvc
}

func composeVolumeToPvc(name string, labels map[string]string, volume *ir.Volume) *coreapply.PersistentVolumeClaimApplyConfiguration {
	name = util.Sanitize(name)
	accessMode := core.ReadWriteOnce
	if volume.IsShared() {
		accessMode = core.ReadWriteMany
	}

	spec := coreapply.PersistentVolumeClaimSpec().WithAccessModes(accessMode).
		WithResources(coreapply.VolumeResourceRequirements().WithRequests(core.ResourceList{"storage": volume.Size("1G")}))
	if storageClass := util.StorageClass(volume.Labels()); storageClass != nil {
		spec.WithStorageClassName(*storageClass)
	}
	return (&coreapply.PersistentVolumeClaimApplyConfiguration{}).WithName(name).WithKind("PersistentVolumeClaim").WithAPIVersion("v1").WithLabels(labels).WithSpec(spec)
}

func composeServiceToPodDisruptionBudget(workload *ir.Service, refSlug string, labels map[string]string) *policyapply.PodDisruptionBudgetApplyConfiguration {
	replicas := composeServiceToReplicas(workload.AsCompose())
	if replicas == nil || *replicas <= 1 {
		return nil
	}

	return (&policyapply.PodDisruptionBudgetApplyConfiguration{}).WithName(workload.Name + refSlug).WithKind("PodDisruptionBudget").WithAPIVersion("policy/v1").WithLabels(labels).
		WithAnnotations(util.Annotations(workload.Labels(), "PodDisruptionBudget")).
		WithSpec(policyapply.PodDisruptionBudgetSpec().WithMaxUnavailable(intstr.FromString("50%")).
			WithSelector(metaapply.LabelSelector().WithMatchLabels(labels)))
}

// Objects combines all possible resources the conversion process could produce
type Objects struct {
	// Deployments
	CiliumNetworkPolicies  []unstructured.Unstructured
	Deployments            []*appsapply.DeploymentApplyConfiguration
	StatefulSets           []*appsapply.StatefulSetApplyConfiguration
	Services               []*coreapply.ServiceApplyConfiguration
	PersistentVolumeClaims []*coreapply.PersistentVolumeClaimApplyConfiguration
	Secrets                []*coreapply.SecretApplyConfiguration // You don't have to create secrets for all values. A reference is also possible with _ref_ and _secretRef_.
	ServiceMonitors        []unstructured.Unstructured
	Ingresses              []*networkingapply.IngressApplyConfiguration
	PodDisruptionBudgets   []*policyapply.PodDisruptionBudgetApplyConfiguration
	Others                 []unstructured.Unstructured
}

func (o Objects) Append(other Objects) Objects {
	// Merge PVCs while avoiding duplicates based on the name
	pvcs := o.PersistentVolumeClaims
	nameSet := make(map[string]bool)
	for _, pvc := range pvcs {
		nameSet[*pvc.Name] = true
	}
	for _, pvc := range other.PersistentVolumeClaims {
		if !nameSet[*pvc.Name] {
			pvcs = append(pvcs, pvc)
			nameSet[*pvc.Name] = true
		}
	}

	return Objects{
		CiliumNetworkPolicies:  append(o.CiliumNetworkPolicies, other.CiliumNetworkPolicies...),
		Deployments:            append(o.Deployments, other.Deployments...),
		StatefulSets:           append(o.StatefulSets, other.StatefulSets...),
		Services:               append(o.Services, other.Services...),
		ServiceMonitors:        append(o.ServiceMonitors, other.ServiceMonitors...),
		PersistentVolumeClaims: pvcs,
		Secrets:                append(o.Secrets, other.Secrets...),
		Ingresses:              append(o.Ingresses, other.Ingresses...),
		PodDisruptionBudgets:   append(o.PodDisruptionBudgets, other.PodDisruptionBudgets...),
		Others:                 append(o.Others, other.Others...),
	}
}

func sortPersistentVolumeClaims(pvcs []*coreapply.PersistentVolumeClaimApplyConfiguration) {
	slices.SortFunc(pvcs, func(a, b *coreapply.PersistentVolumeClaimApplyConfiguration) int {
		return strings.Compare(ptr.Deref(a.Name, ""), ptr.Deref(b.Name, ""))
	})
}
