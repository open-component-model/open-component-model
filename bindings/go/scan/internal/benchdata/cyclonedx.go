package benchdata

import (
	"math"
	"strconv"
)

// seed is the seed of every generator in this package.
const seed = 1

const (
	// UnscoredEvery is the distance between vulnerabilities of a CycloneDX document that
	// carry a severity but no score.
	UnscoredEvery = 50
	// UnratedEvery is the distance between vulnerabilities of a CycloneDX document that
	// carry no rating at all. A vulnerability that is both is unrated.
	UnratedEvery = 97
	// SecondAffectedEvery is the distance between vulnerabilities of a CycloneDX document
	// that affect two components instead of one.
	SecondAffectedEvery = 4
)

// words is the vocabulary of generated descriptions.
var words = [...]string{
	"allows", "attacker", "arbitrary", "buffer", "bypass", "certificate", "code", "crafted", "denial",
	"execution", "function", "handling", "heap", "improper", "input", "integer", "issue", "library",
	"memory", "overflow", "parsing", "remote", "request", "service", "validation", "versions", "when",
}

// severityOnly are the rating sources that give a severity without a score, in the order
// Trivy writes them between the scored ones.
var severityOnly = [...]string{"alma", "amazon", "azure", "cbl-mariner", "oracle-oval", "photon", "ubuntu"}

// Vulnerabilities returns the number of vulnerabilities CycloneDX generates for the given
// arguments.
func Vulnerabilities(components int, vulnsPerComponent float64) int {
	return int(math.Round(float64(components) * vulnsPerComponent))
}

// CycloneDX returns a CycloneDX 1.7 JSON document in the shape and formatting of Trivy's
// output: one operating-system component, the given number of package components and
// Vulnerabilities(components, vulnsPerComponent) vulnerabilities spread evenly over them.
//
// Every vulnerability has a unique id and affects one component, every
// SecondAffectedEvery-th a second one. Every UnratedEvery-th has no rating, every
// UnscoredEvery-th of the others a severity but no score.
func CycloneDX(components int, vulnsPerComponent float64) []byte {
	rng := newPRNG(seed)
	vulns := Vulnerabilities(components, vulnsPerComponent)

	// A component takes about 1.1 KiB, a vulnerability about 3.5 KiB.
	b := make([]byte, 0, 4096+components*1300+vulns*3800)
	b = append(b, `{
  "$schema": "http://cyclonedx.org/schema/bom-1.7.schema.json",
  "bomFormat": "CycloneDX",
  "specVersion": "1.7",
  "serialNumber": "urn:uuid:00000000-0000-4000-8000-000000000001",
  "version": 1,
  "metadata": {
    "timestamp": "2026-01-01T00:00:00+00:00",
    "tools": {
      "components": [
        {
          "type": "application",
          "manufacturer": {
            "name": "Aqua Security Software Ltd."
          },
          "group": "aquasecurity",
          "name": "trivy",
          "version": "0.76.2"
        }
      ]
    },
    "component": {
      "bom-ref": "00000000-0000-4000-8000-000000000002",
      "type": "container",
      "name": "benchdata/image",
      "properties": [
        {
          "name": "aquasecurity:trivy:SchemaVersion",
          "value": "2"
        }
      ]
    }
  },
  "components": [
    {
      "bom-ref": "00000000-0000-4000-8000-000000000003",
      "type": "operating-system",
      "name": "alpine",
      "version": "3.15.0",
      "properties": [
        {
          "name": "aquasecurity:trivy:Class",
          "value": "os-pkgs"
        },
        {
          "name": "aquasecurity:trivy:Type",
          "value": "alpine"
        }
      ]
    }`...)
	for i := range components {
		b = append(b, `,
    {
      "bom-ref": "`...)
		b = appendPURL(b, i)
		b = append(b, `",
      "type": "library",
      "supplier": {
        "name": "Benchdata Maintainer <maintainer@example.org>"
      },
      "name": "`...)
		b = appendName(b, i)
		b = append(b, `",
      "version": "`...)
		b = appendVersion(b, i)
		b = append(b, `",
      "licenses": [
        {
          "license": {
            "id": "MIT"
          }
        }
      ],
      "purl": "`...)
		b = appendPURL(b, i)
		b = append(b, `",
      "properties": [
        {
          "name": "aquasecurity:trivy:LayerDiffID",
          "value": "layer-diff-`...)
		b = strconv.AppendInt(b, int64(i%7), 10)
		b = append(b, `-0000000000000000000000000000000000000000000000000000000000"
        },
        {
          "name": "aquasecurity:trivy:LayerDigest",
          "value": "layer-`...)
		b = strconv.AppendInt(b, int64(i%7), 10)
		b = append(b, `-000000000000000000000000000000000000000000000000000000000000000"
        },
        {
          "name": "aquasecurity:trivy:PkgID",
          "value": "`...)
		b = appendName(b, i)
		b = append(b, '@')
		b = appendVersion(b, i)
		b = append(b, `"
        },
        {
          "name": "aquasecurity:trivy:PkgType",
          "value": "alpine"
        },
        {
          "name": "aquasecurity:trivy:SrcName",
          "value": "`...)
		b = appendName(b, i)
		b = append(b, `"
        },
        {
          "name": "aquasecurity:trivy:SrcVersion",
          "value": "`...)
		b = appendVersion(b, i)
		b = append(b, `"
        }
      ]
    }`...)
	}
	b = append(b, `
  ],
  "dependencies": [
    {
      "ref": "00000000-0000-4000-8000-000000000002",
      "dependsOn": [
        "00000000-0000-4000-8000-000000000003"
      ]
    },
    {
      "ref": "00000000-0000-4000-8000-000000000003",
      "dependsOn": [`...)
	for i := range components {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `
        "`...)
		b = appendPURL(b, i)
		b = append(b, '"')
	}
	b = append(b, `
      ]
    }
  ],
  "vulnerabilities": [`...)
	for i := range vulns {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendVulnerability(b, rng, i, vulns, components)
	}
	b = append(b, `
  ]
}
`...)
	return b
}

func appendName(b []byte, i int) []byte {
	b = append(b, "package-"...)
	return strconv.AppendInt(b, int64(i), 10)
}

func appendVersion(b []byte, i int) []byte {
	b = strconv.AppendInt(b, int64(1+i%9), 10)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(i%37), 10)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(i%11), 10)
	b = append(b, "-r"...)
	return strconv.AppendInt(b, int64(i%5), 10)
}

func appendPURL(b []byte, i int) []byte {
	b = append(b, "pkg:apk/alpine/"...)
	b = appendName(b, i)
	b = append(b, '@')
	b = appendVersion(b, i)
	return append(b, "?arch=x86_64&distro=3.15.0"...)
}

func appendID(b []byte, i int) []byte {
	b = append(b, "CVE-"...)
	b = strconv.AppendInt(b, int64(2015+i%10), 10)
	b = append(b, '-')
	return strconv.AppendInt(b, int64(10000+i), 10)
}

func appendRating(b []byte, source string, score float64, method, vector string) []byte {
	b = append(b, `
        {
          "source": {
            "name": "`...)
	b = append(b, source...)
	b = append(b, `"
          },`...)
	if method != "" {
		b = append(b, `
          "score": `...)
		b = strconv.AppendFloat(b, score, 'f', 1, 64)
		b = append(b, ',')
	}
	b = append(b, `
          "severity": "high"`...)
	if method != "" {
		b = append(b, `,
          "method": "`...)
		b = append(b, method...)
		b = append(b, `",
          "vector": "`...)
		b = append(b, vector...)
		b = append(b, '"')
	}
	return append(b, `
        }`...)
}

func appendVulnerability(b []byte, rng *prng, i, vulns, components int) []byte {
	const (
		v2 = "AV:N/AC:L/Au:N/C:N/I:N/A:P"
		v3 = "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H"
	)
	b = append(b, `
    {
      "id": "`...)
	b = appendID(b, i)
	b = append(b, `",
      "source": {
        "name": "alpine",
        "url": "https://secdb.alpinelinux.org/"
      },
      "ratings": [`...)
	switch {
	case (i+1)%UnratedEvery == 0:
	case (i+1)%UnscoredEvery == 0:
		for n, source := range severityOnly {
			if n > 0 {
				b = append(b, ',')
			}
			b = appendRating(b, source, 0, "", "")
		}
	default:
		score := float64(rng.intN(100)) / 10
		for _, source := range severityOnly[:4] {
			b = appendRating(b, source, 0, "", "")
			b = append(b, ',')
		}
		b = appendRating(b, "ghsa", score, "CVSSv31", v3)
		b = append(b, ',')
		b = appendRating(b, "nvd", 5, "CVSSv2", v2)
		b = append(b, ',')
		b = appendRating(b, "nvd", score, "CVSSv31", v3)
		for _, source := range severityOnly[4:6] {
			b = append(b, ',')
			b = appendRating(b, source, 0, "", "")
		}
		b = append(b, ',')
		b = appendRating(b, "redhat", score, "CVSSv31", v3)
		b = append(b, ',')
		b = appendRating(b, severityOnly[6], 0, "", "")
	}
	b = append(b, `
      ],
      "cwes": [
        787
      ],
      "description": "`...)
	for n := range 40 + rng.intN(160) {
		if n > 0 {
			b = append(b, ' ')
		}
		b = append(b, words[rng.intN(len(words))]...)
	}
	b = append(b, `",
      "recommendation": "Upgrade to a fixed version",
      "advisories": [`...)
	for n := range 2 + rng.intN(8) {
		if n > 0 {
			b = append(b, ',')
		}
		b = append(b, `
        {
          "url": "https://advisories.example.org/`...)
		b = appendID(b, i)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(n), 10)
		b = append(b, `"
        }`...)
	}
	b = append(b, `
      ],
      "published": "2022-03-25T09:15:08+00:00",
      "updated": "2026-10-14T07:16:44+00:00",
      "affects": [`...)
	// Spread the vulnerabilities evenly over the components.
	first := i * components / vulns
	b = appendAffected(b, first)
	if (i+1)%SecondAffectedEvery == 0 && components > 1 {
		b = append(b, ',')
		b = appendAffected(b, (first+1)%components)
	}
	return append(b, `
      ]
    }`...)
}

func appendAffected(b []byte, component int) []byte {
	b = append(b, `
        {
          "ref": "`...)
	b = appendPURL(b, component)
	b = append(b, `",
          "versions": [
            {
              "version": "`...)
	b = appendVersion(b, component)
	return append(b, `",
              "status": "affected"
            }
          ]
        }`...)
}
