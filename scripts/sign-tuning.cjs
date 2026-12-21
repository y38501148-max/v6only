// Run locally with node scripts/sign-tuning.cjs after editing the revision and timings.
const {generateKeyPairSync, sign, createPublicKey} = require("node:crypto");
const fs = require("node:fs"), path = require("node:path");
const file = path.join(__dirname,"../updates/tuning-v1.json");
const dir = path.join(require("node:os").homedir(), ".config/v6only-release");
const key = path.join(dir, "tuning.pem");
if (!fs.existsSync(key) && !fs.existsSync(file)) {
  fs.mkdirSync(dir, {recursive:true,mode:0o700});
  const {privateKey}=generateKeyPairSync("ed25519");
  fs.writeFileSync(key,privateKey.export({type:"pkcs8",format:"pem"}),{mode:0o600,flag:"wx"});
}
const privateKey = fs.readFileSync(key);
const pub = createPublicKey(privateKey).export({format:"jwk"}).x;
if(fs.existsSync(file) && !fs.readFileSync(path.join(__dirname,"../core/tuning.go"),"utf8").includes(pub)) throw Error("Unexpected release key");
const data = JSON.stringify({revision:2, stagger_ms:25, alternate_ms:180, retry_seconds:8, dns_hedge_ms:55});
fs.writeFileSync(file,JSON.stringify({data,signature:sign(null,Buffer.from(data),privateKey).toString("base64")})+"\n");
console.log(pub);
