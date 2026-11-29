#!/usr/bin/env python3
"""Filter Trivy's Debian matches by the built client's owned DT_NEEDED closure.

Exit 1: runtime advisories requiring triage. Exit 2: incomplete/invalid coverage.
No advisory matching or exception database lives here. Initially no exceptions
are accepted; scanner suppressions are rejected, including expired exceptions.
"""
import json
import pathlib
import re
import sys


def gate(root, report):
    required = {}
    paths = set()
    for line in (root / 'runtime.tsv').read_text().splitlines():
        name, version, path = line.split('\t')
        if not name or not version or not path.startswith('/'):
            raise ValueError('invalid Debian ownership record')
        if name in required and required[name] != version:
            raise ValueError('conflicting package versions')
        required[name] = version
        paths.add(path)
    if not {'libopus0', 'libportaudio2', 'libc6'} <= required.keys():
        raise ValueError('missing expected client audio/C runtime packages')
    needed = re.findall(r'\(NEEDED\).*\[([^\]]+)\]', (root / 'needed.txt').read_text())
    loader = (root / 'ldd.txt').read_text()
    resolved = set()
    names = set()
    for line in loader.splitlines():
        fields = line.split()
        if fields and fields[0].startswith('linux-vdso.so.'):
            continue
        if len(fields) == 4 and fields[1] == '=>' and fields[2].startswith('/'):
            names.add(fields[0])
            resolved.add(fields[2])
        elif len(fields) == 2 and fields[0].startswith('/'):
            resolved.add(fields[0])
        else:
            raise ValueError('unresolved/unrecognized loader record: ' + line)
    if not needed or not set(needed) <= names or paths != resolved:
        raise ValueError('incomplete DT_NEEDED/loader/ownership coverage')
    if report.get('SchemaVersion') != 2 or report['Metadata']['OS']['Family'] != 'debian':
        raise ValueError('expected Debian Trivy JSON inventory')
    results = [r for r in report['Results'] if r.get('Class') == 'os-pkgs' and r.get('Type') == 'debian']
    if len(results) != 1:
        raise ValueError('expected one Debian package result')
    result = results[0]
    # Trivy v0.76 splits Debian Version/Release/Epoch. Its package ID preserves
    # dpkg's complete version verbatim (including epoch and Debian revision).
    scanned = {(p['Name'], p['ID']) for p in result['Packages']}
    missing = {(name, name + '@' + version) for name, version in required.items()} - scanned
    if missing:
        raise ValueError('Incomplete runtime inventory: ' + repr(sorted(missing)))
    # Empty initial exceptions: do not inherit scanner/default/repository ignores.
    if any(r.get('ExperimentalModifiedFindings') or r.get('IgnoredVulnerabilities') for r in report['Results']):
        raise ValueError('scanner suppressions are not accepted; triage explicitly')
    runtime = []
    for vuln in result.get('Vulnerabilities', []):
        if vuln['PkgName'] not in required:
            continue
        if vuln['InstalledVersion'] != required[vuln['PkgName']]:
            raise ValueError('runtime finding version differs from owned package')
        if not vuln.get('VulnerabilityID') or vuln.get('Severity') not in {
            'UNKNOWN', 'LOW', 'MEDIUM', 'HIGH', 'CRITICAL'
        }:
            raise ValueError('invalid advisory identity/severity')
        runtime.append(vuln)
    blocked = [v for v in runtime if v['Severity'] in {'HIGH', 'CRITICAL', 'UNKNOWN'}]
    print(json.dumps({'scope': 'Debian DT_NEEDED closure; NOT dlopen plugins',
                      'packages': required, 'runtime_findings': runtime,
                      'triage_required': len(blocked)}, indent=2))
    return 1 if blocked else 0


if __name__ == '__main__':
    try:
        status = gate(pathlib.Path(sys.argv[1]), json.loads(pathlib.Path(sys.argv[2]).read_text()))
    except (OSError, ValueError, KeyError, TypeError, IndexError) as error:
        print('COVERAGE/OPERATIONAL ERROR: ' + str(error), file=sys.stderr)
        status = 2
    sys.exit(status)
