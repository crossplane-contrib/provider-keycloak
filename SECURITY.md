# Security Policy

## Reporting a Vulnerability

Do not open a public issue for an unpatched security vulnerability.

For vulnerabilities affecting provider-keycloak, use the [Crossplane security reporting process](https://github.com/crossplane/crossplane/security/policy):

- Open a private security advisory from the provider repository's **Security** tab, if available; or
- Email `crossplane-security@lists.cncf.io`.

Include the affected provider version, a description of the impact, reproduction steps, and any relevant logs or manifests. Do not include credentials or other sensitive data.

Crossplane's security team coordinates disclosure and patch timelines. Please do not disclose details publicly before that process is complete.

## Upstream Components

Report vulnerabilities in Keycloak itself through the [Keycloak security process](https://www.keycloak.org/security).

For vulnerabilities in `terraform-provider-keycloak`, follow that project's security policy. If the issue also affects this provider, notify the Crossplane security contacts above so coordinated remediation can be planned.

## Already Public Reports

If an issue has already been disclosed publicly, avoid posting additional exploit details. Reference the existing report in the private security report and identify affected versions and possible mitigations.
