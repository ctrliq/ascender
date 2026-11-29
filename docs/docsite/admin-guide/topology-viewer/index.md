---
title: Topology Viewer
description: Use the topology viewer to see node types, node health, and node details for an Ascender mesh topology.
weight: 33
---

The topology viewer allows you to view node type, node health, and specific details about each node if you already have a mesh topology deployed. In order to access the topology viewer from the Ascender user interface, you must have System Administrator or System Auditor permissions.

To access the topology viewer from the Ascender user interface:

1. In the Administration menu from the left navigation bar, click **Topology View**.

   The Topology View opens and displays a graphic representation of how each receptor node links together.

   ![Topology View showing the receptor nodes of a mesh and the links between them](/assets/images/topology-viewer-initial-view.webp)

2. To adjust the zoom levels, refresh the current view, or manipulate the graphic views, use the control buttons on the upper right-hand corner of the window.

   ![Topology View control buttons for zoom, fit to screen, reset, and legend toggle](/assets/images/topology-viewer-view-controls.webp)

   You can also click and drag to pan around, and use the scroll wheel on your mouse or trackpad to zoom. The fit-to-screen feature automatically scales the graphic to fit on the screen and repositions it in the center. It is particularly useful when you want to see a large mesh in its entirety.

   ![Topology View zoomed in on a group of nodes](/assets/images/topology-viewer-zoomed-view.webp)

   To reset the view to its default view, click **Reset zoom**.

3. Refer to the Legend to the left of the graphic to identify the type of nodes that are represented.

   If the Legend is not present, use the toggle on the upper right corner of the window to enable it.

   The Legend shows the [node status](../instances#manage-instances) by color, which is indicative of the health of the node. The status of **Error** in the legend encompasses the **Unavailable** state (as displayed in the Instances list view) plus any future error conditions encountered in later versions of Ascender. Also depicted in the legend are the link statuses:

   - **Established**: this is a link state that indicates a peer connection between nodes that are either ready, unavailable, or disabled
   - **Adding**: this is a link state indicating a peer connection between nodes that was selected to be added to the mesh topology
   - **Removing**: this is a link state indicating a peer connection between nodes that was selected to be removed from the topology

4. Hover over a node and the connectors highlight to show its immediate connected nodes (peers), or click on a node to retrieve details about it, such as its hostname, node type, and status.

   ![Topology View with a node selected, its peers highlighted, and its details shown in a side panel](/assets/images/topology-viewer-node-hover-click.webp)

5. Click on the link for the instance hostname from the details displayed, and you will be redirected to its Details page that provides more information about that node, most notably for information about an `Error` status, as in the example below.

   ![Topology View node details panel for a node in the Error state with a link to the instance](/assets/images/topology-viewer-node-view.webp)

   ![Instance Details page for the selected node showing its status and health information](/assets/images/topology-viewer-instance-details.webp)

At the bottom of the Details view, you can remove the instance, run a health check on the instance on an as-needed basis, or unassign jobs from the instance. By default, jobs can be assigned to each node. However, you can disable it to exclude the node from having any jobs running on it.

For more information on creating new nodes and scaling the mesh, refer to [Instances](../instances).

## Job Radar

**Job Radar**, under **Views** below **Dashboard**, shows where jobs run, live. It is available to system administrators and system auditors.

- Each instance that runs jobs (control, execution and hybrid nodes) is a circle in the middle. Its color, and the ring around it, show the share of its capacity that running jobs use: green when idle, through amber, to red when full. A gray, dashed circle is a disabled or unready instance, and a circle that pulses has jobs running.
- With **Instance groups** on, the middle shows instance groups as hexagons instead, colored by the capacity their instances use. A hexagon shows how many instances the group has, or **K8s** for a container group. This is the default on a site with more than 15 instances, and the page remembers the choice in the browser. Click a group to expand it: its instances gather around it, and the jobs that ran on them link from the instance rather than the group. Click it again to collapse it, and Shift+click it to open the group's details.
- Each inventory sits on the outer ring: a square for a regular inventory, a triangle for a smart inventory and a diamond for a constructed inventory. A small amber dot marks an inventory with jobs waiting to start.
- A link joins an instance (or the instance group that ran the job) to an inventory when jobs, ad hoc commands or inventory updates against that inventory ran on that instance within the selected window: **Now**, the default, or the last 15 minutes to 24 hours. **Now** shows only the jobs that are waiting or running; a job that finishes while the page is open stays on it for five seconds, long enough to show how it ended, and then leaves. The page remembers the window you picked. The more jobs, the thicker and warmer in color the link. A link with jobs running animates, with dots travelling from the instance to the inventory.
- When a job starts, a flash travels down its link. When it finishes, a ripple spreads from its inventory: green for success, red for failure or error, gray for canceled.

The page updates as job statuses change and reads the instances' capacity again every 20 seconds. Hover over an instance, inventory or link to highlight its connections and list its recent jobs, and click an instance or inventory to open its details. The view keeps the whole radar on the screen as it changes, until you zoom or pan it yourself; **Fit to screen** brings it back and resumes that. **Idle inventories**, off by default, also shows the inventories with no jobs in the window. Adding `?demo=1` to the page's address shows a made-up, busy cluster instead of live data.
