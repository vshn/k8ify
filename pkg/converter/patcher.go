package converter

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"hash"
	"maps"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"

	apps "k8s.io/client-go/applyconfigurations/apps/v1"
	core "k8s.io/client-go/applyconfigurations/core/v1"
)

var (
	emptyHash = sha256.New().Sum(nil)
)

func isModifiedImage(image string, modifiedImages []string) bool {
	for _, modifiedImage := range modifiedImages {
		// check if we have an exact match
		if image == modifiedImage {
			return true
		}
		// check if we have a suffix match. For this we must ensure that the modifiedImage string starts with a "/",
		// otherwise we might get nonsensical partial matches
		if !strings.HasPrefix(modifiedImage, "/") {
			modifiedImage = "/" + modifiedImage
		}
		if strings.HasSuffix(image, modifiedImage) {
			return true
		}
	}
	return false
}

func getSecretByName(secrets []*core.SecretApplyConfiguration, name string) (*core.SecretApplyConfiguration, error) {
	for i := range secrets {
		if secrets[i] != nil && secrets[i].Name != nil && *secrets[i].Name == name {
			return secrets[i], nil
		}
	}
	return nil, fmt.Errorf("secret %q not found", name)
}

// We sort beforehand to not depend on the order of key-value entries
func hashSecret(secret *core.SecretApplyConfiguration, hasher hash.Hash) {
	sortedKeys := slices.Collect(maps.Keys(secret.StringData))
	slices.Sort(sortedKeys)

	for _, k := range sortedKeys {
		hasher.Write([]byte(k))
		hasher.Write([]byte(secret.StringData[k]))
	}
}

func hashSecrets(secrets []*core.SecretApplyConfiguration, hasher hash.Hash) {
	for _, secret := range secrets {
		hashSecret(secret, hasher)
	}
}

func patchPodTemplate(template *core.PodTemplateSpecApplyConfiguration, secrets []*core.SecretApplyConfiguration, modifiedImages []string, forceRestartAnnotation map[string]string) {
	matchingSecrets := []*core.SecretApplyConfiguration{}
	modified := false
	for _, container := range template.Spec.Containers {
		for _, env := range container.EnvFrom {
			if env.SecretRef == nil {
				continue
			}
			secret, err := getSecretByName(secrets, *env.SecretRef.Name)
			if err != nil {
				logrus.Infof("Container %v: %s", container.Name, err.Error())
				continue
			}
			matchingSecrets = append(matchingSecrets, secret)
		}
		for _, env := range container.Env {
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
				continue
			}
			secret, err := getSecretByName(secrets, *env.ValueFrom.SecretKeyRef.Name)
			if err != nil {
				logrus.Infof("Container %v: %s", container.Name, err.Error())
				continue
			}
			matchingSecrets = append(matchingSecrets, secret)
		}
		if isModifiedImage(*container.Image, modifiedImages) {
			modified = true
		}
	}
	if template.Spec.ImagePullSecrets != nil {
		for _, auth := range template.Spec.ImagePullSecrets {
			secret, err := getSecretByName(secrets, *auth.Name)
			if err != nil {
				logrus.Infof("ImagePullSecret: %s", err.Error())
				continue
			}
			matchingSecrets = append(matchingSecrets, secret)
		}
	}

	hasher := sha256.New()
	hashSecrets(matchingSecrets, hasher)
	hashSum := hasher.Sum(nil)
	if !bytes.Equal(hashSum, emptyHash) {
		template.WithAnnotations(map[string]string{
			"k8ify.restart-trigger-config": fmt.Sprintf("%x", hashSum),
		})
	}
	if modified {
		template.WithAnnotations(forceRestartAnnotation)
	}
}

func PatchDeployments(deployments []*apps.DeploymentApplyConfiguration, modifiedImages []string, secrets []*core.SecretApplyConfiguration, forceRestartAnnotation map[string]string) {
	for _, deployment := range deployments {
		patchPodTemplate(deployment.Spec.Template, secrets, modifiedImages, forceRestartAnnotation)
	}
}

func PatchStatefulSets(statefulSets []*apps.StatefulSetApplyConfiguration, modifiedImages []string, secrets []*core.SecretApplyConfiguration, forceRestartAnnotation map[string]string) {
	for _, statefulSet := range statefulSets {
		patchPodTemplate(statefulSet.Spec.Template, secrets, modifiedImages, forceRestartAnnotation)
	}
}
