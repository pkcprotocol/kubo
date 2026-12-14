var test = require('tape')
var fs = require('fs')
var path = require('path')
var cp = require('child_process')
var ipfs = path.join(__dirname, '..', 'bin', 'ipfs')

if (process.platform === 'win32') {
  ipfs += '.exe'
}

test('ensure ipfs bin path exists', function (t) {
  t.plan(4)
  fs.stat(ipfs, function (err, stats) {
    t.error(err, 'ipfs bin should stat without error')
    cp.exec([ipfs, 'version'].join(' '), function (err, stdout, stderr) {
      t.error(err, 'ipfs runs without error')
      t.true(stdout.indexOf('ipfs version') >= 0, 'ipfs version retrieved')
      t.false(stderr, 'no stderr output')
    })
  })
})
