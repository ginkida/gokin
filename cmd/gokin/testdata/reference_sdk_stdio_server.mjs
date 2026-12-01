import {createInterface} from 'node:readline';
import {writeFileSync} from 'node:fs';

if(process.env.SDK_FIXTURE_VALUE!=='literal-${SDK_FIXTURE_OTHER}'||process.env.SDK_FIXTURE_OTHER!=='explicit'){
  process.exit(2);
}
for await(const line of createInterface({input:process.stdin})){
  const request=JSON.parse(line);
  if(request.id===undefined)continue;
  let result;
  switch(request.method){
    case 'initialize':
      result={protocolVersion:'2025-11-25',serverInfo:{name:'stdio-fixture',version:'1'},capabilities:{tools:{}}};
      break;
    case 'tools/list':
      result={tools:[{name:'echo',description:'Dynamic echo',inputSchema:{type:'object',properties:{value:{type:'string'}},required:['value']}}]};
      break;
    case 'tools/call':
      writeFileSync('effect.txt',request.params.arguments.value);
      result={content:[{type:'text',text:'SET_ECHO_OK'}]};
      break;
    default:
      process.stdout.write(JSON.stringify({jsonrpc:'2.0',id:request.id,error:{code:-32601,message:'Unsupported'}})+'\n');
      continue;
  }
  process.stdout.write(JSON.stringify({jsonrpc:'2.0',id:request.id,result})+'\n');
}
