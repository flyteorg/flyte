package namespaceutils

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const orgTemplate = "{{ org }}"
const projectTemplate = "{{ project }}"
const domainTemplate = "{{ domain }}"

// GetNamespaceName returns kubernetes namespace name according to user defined template from config
func GetNamespaceName(template string, org, project, domain string) string {
	return strings.NewReplacer(
		orgTemplate, org,
		projectTemplate, project,
		domainTemplate, domain,
	).Replace(template)
}

var repeatedDashes = regexp.MustCompile("-{2,}")

// MappedNamespace renders template for a project-domain, or returns defaultNamespace when
// template is empty. Dashes left by an empty placeholder, such as {{ org }} without an org,
// are dropped; dashes inside a value are kept. It fails if the result is not a valid
// namespace name.
func MappedNamespace(template, defaultNamespace, org, project, domain string) (string, error) {
	if template == "" {
		return defaultNamespace, nil
	}
	// Drop the dashes an empty placeholder leaves before the values go in: a value
	// may hold repeated dashes of its own, such as a project named team--app.
	skeleton := template
	for placeholder, value := range map[string]string{orgTemplate: org, projectTemplate: project, domainTemplate: domain} {
		if value == "" {
			skeleton = strings.ReplaceAll(skeleton, placeholder, "")
		}
	}
	skeleton = strings.Trim(repeatedDashes.ReplaceAllString(skeleton, "-"), "-")
	namespace := GetNamespaceName(skeleton, org, project, domain)
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return "", fmt.Errorf("namespace %q for project %q and domain %q is not a valid Kubernetes namespace name: %s",
			namespace, project, domain, strings.Join(errs, "; "))
	}
	return namespace, nil
}

// GetNameWithNamespacedPrefix returns a name with the given prefix prepended
func GetNameWithNamespacedPrefix(prefix, name string) string {
	return prefix + name
}
