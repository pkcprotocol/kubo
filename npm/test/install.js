const fs = require('fs-extra')
const path = require('path')
const test = require('tape')
const execa = require('execa')
const cachedir = require('cachedir')

/*
  Test that correct kubo is downloaded during npm install.
*/

const expectedVersion = require('../package.json').version

async function clean () {
  await fs.remove(path.join(__dirname, 'fixtures', 'example-project', 'node_modules'))
  await fs.remove(path.join(__dirname, 'fixtures', 'example-project', 'package-lock.json'))
  await fs.remove(cachedir('npm-kubo'))
}

test.onFinish(clean)

test('Ensure kubo defined in package.json is fetched on dependency install', async (t) => {
  await clean()

  const exampleProjectRoot = path.join(__dirname, 'fixtures', 'example-project')

  // from `example-project`, install the module
  execa.sync('npm', ['install'], {
    cwd: exampleProjectRoot
  })

  // confirm package.json is correct
  const fetchedVersion = require(path.join(exampleProjectRoot, 'node_modules', 'kubo', 'package.json')).version
  t.ok(expectedVersion === fetchedVersion, `package.json versions match '${expectedVersion}'`)

  // confirm binary is correct
  // On Windows bin/ipfs is a node script; the binary is linked next to it as bin/ipfs.exe
  const binary = path.join(exampleProjectRoot, 'node_modules', 'kubo', 'bin', process.platform === 'win32' ? 'ipfs.exe' : 'ipfs')
  const versionRes = execa.sync(binary, ['--version'], {
    cwd: exampleProjectRoot
  })

  // A pkcprotocol build reports the upstream release it is built from: 0.43.2-pkc.1 prints 0.43.2
  const binaryVersion = expectedVersion.replace(/-pkc\.[0-9]+$/, '')
  t.ok(versionRes.stdout === `ipfs version ${binaryVersion}`, `ipfs --version output match '${binaryVersion}'`)

  t.end()
})
