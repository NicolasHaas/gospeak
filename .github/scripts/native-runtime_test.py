#!/usr/bin/env python3
"""Offline policy/operational negative controls using the actual workflow helpers."""
import copy
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent


class RuntimeGate(unittest.TestCase):
    def test_policy_and_coverage(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            version = '2:1.0-1+deb12u1'
            packages = ['libopus0', 'libportaudio2', 'libc6', 'libx11-6']
            paths = ['/lib/' + name + '.so' for name in packages]
            (root / 'runtime.tsv').write_text(''.join(
                f'{name}\t{version}\t{path}\n' for name, path in zip(packages, paths)))
            (root / 'needed.txt').write_text(' (NEEDED) Shared library: [libopus0.so]\n')
            (root / 'ldd.txt').write_text(''.join(
                f'{name}.so => {path} (0x123)\n' for name, path in zip(packages, paths)))
            report = {'SchemaVersion': 2, 'Metadata': {'OS': {'Family': 'debian'}},
                      'Results': [{'Class': 'os-pkgs', 'Type': 'debian',
                                   'Packages': [{'Name': n, 'ID': n + '@' + version,
                                                 'Epoch': 2, 'Version': '1.0', 'Release': '1+deb12u1'}
                                                for n in packages]}]}

            def run(data, expected):
                (root / 'scan.json').write_text(json.dumps(data))
                done = subprocess.run([sys.executable, str(HERE / 'native-runtime.py'),
                                       str(root), str(root / 'scan.json')], capture_output=True, text=True)
                self.assertEqual(done.returncode, expected, done.stdout + done.stderr)
                return done

            run(report, 0)
            # Recorded scanner fields, checked against the independent dpkg inputs.
            recorded = json.loads((HERE / 'testdata/trivy-0.76.2-debian-packages.json').read_text())
            installed = {'libc6': '2.36-9+deb12u14', 'libopus0': '1.3.1-3',
                         'libportaudio2': '19.6.0-1.2', 'libx11-6': '2:1.8.4-2+deb12u2'}
            (root / 'runtime.tsv').write_text(''.join(
                f'{name}\t{installed[name]}\t{path}\n' for name, path in zip(packages, paths)))
            run(recorded, 0)
            for scenario in ['missing-recorded-package', 'wrong-recorded-version']:
                with self.subTest(scenario=scenario):
                    data = copy.deepcopy(recorded)
                    if scenario == 'missing-recorded-package':
                        data['Results'][0]['Packages'].pop()
                    else:
                        data['Results'][0]['Packages'][0]['ID'] = 'libc6@0.0'
                    self.assertIn('Incomplete runtime inventory', run(data, 2).stderr)
            (root / 'runtime.tsv').write_text(''.join(
                f'{name}\t{version}\t{path}\n' for name, path in zip(packages, paths)))
            for severity in ['LOW', 'MEDIUM', 'HIGH', 'CRITICAL', 'UNKNOWN']:
                for package in packages + ['linux-libc-dev', 'libsqlite3-0']:
                    with self.subTest(severity=severity, package=package):
                        data = copy.deepcopy(report)
                        data['Results'][0]['Vulnerabilities'] = [{
                            'PkgName': package, 'InstalledVersion': version,
                            'VulnerabilityID': 'FIXTURE-unpatched', 'Status': 'will_not_fix',
                            'Severity': severity}]
                        done = run(data, int(package in packages and severity in {'HIGH', 'CRITICAL', 'UNKNOWN'}))
                        if package in packages:
                            self.assertIn('FIXTURE-unpatched', done.stdout)
            for scenario in ['missing-package', 'wrong-version', 'wrong-distro', 'empty', 'expired', 'nonmatching']:
                with self.subTest(scenario=scenario):
                    data = copy.deepcopy(report)
                    if scenario == 'missing-package':
                        data['Results'][0]['Packages'].pop()
                    elif scenario == 'wrong-version':
                        data['Results'][0]['Packages'][0]['ID'] = 'libopus0@0.9'
                    elif scenario == 'wrong-distro':
                        data['Metadata']['OS']['Family'] = 'alpine'
                    elif scenario == 'empty':
                        data['Results'] = []
                    else:
                        # No exceptions accepted: expired OR nonmatching suppression
                        # metadata cannot turn a runtime advisory into a clean pass.
                        data['Results'][0]['ExperimentalModifiedFindings'] = [{
                            'Type': 'vulnerability', 'Status': 'ignored',
                            'Statement': scenario + ' exception fixture',
                            'Source': '.trivyignore.yaml'}]
                    run(data, 2)
            (root / 'ldd.txt').write_text('libmissing.so => not found\n')
            run(report, 2)
            (root / 'scan.json').write_text('{bad json')
            done = subprocess.run([sys.executable, str(HERE / 'native-runtime.py'),
                                   str(root), str(root / 'scan.json')], capture_output=True)
            self.assertEqual(done.returncode, 2)
            (root / 'scan.json').unlink()
            done = subprocess.run([sys.executable, str(HERE / 'native-runtime.py'),
                                   str(root), str(root / 'scan.json')], capture_output=True)
            self.assertEqual(done.returncode, 2)

    def test_collector_operational_errors(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            commands = root / 'commands'
            commands.mkdir()
            library = root / 'libfixture.so'
            library.touch()
            binary = root / 'our-built-fixture'
            binary.touch()
            for name, script in {
                'readelf': "printf ' (NEEDED) Shared library: [libfixture.so]\\n'",
                'ldd': f'printf "libfixture.so => {library} (0x123)\\n"',
                'dpkg-query': '''if [[ "$1" == -S ]]; then
    [[ "${FAIL_OWNER:-}" != yes ]] || exit 1
    printf 'libfixture: %s\\n' "$2"
else
    printf 'libfixture\\t1.0\\tinstalled'
fi''',
            }.items():
                path = commands / name
                path.write_text('#!/bin/bash\nset -eu\n' + script + '\n')
                path.chmod(0o755)
            env = dict(os.environ, PATH=str(commands) + os.pathsep + os.environ['PATH'])
            for fail, expected in [('no', 0), ('yes', 2)]:
                env['FAIL_OWNER'] = fail
                done = subprocess.run(['bash', str(HERE / 'native-runtime.sh'), str(binary),
                                       str(root / 'out')], env=env, capture_output=True)
                self.assertEqual(done.returncode, expected, done.stderr)
            (commands / 'ldd').write_text('#!/bin/bash\nexit 47\n')
            done = subprocess.run(['bash', str(HERE / 'native-runtime.sh'), str(binary),
                                   str(root / 'out')], env=env, capture_output=True)
            self.assertEqual(done.returncode, 47)


if __name__ == '__main__':
    unittest.main()
