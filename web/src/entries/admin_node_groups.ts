import { mount } from '../mount'
import Page from '../views/AdminNodesView.vue'
import Assist from '../views/AdminGroupAssistView.vue'
const groupID=Number(new URLSearchParams(location.search).get('assist'))
if(Number.isSafeInteger(groupID) && groupID>0) mount(Assist,{groupID})
else mount(Page, { view: 'groups' })
