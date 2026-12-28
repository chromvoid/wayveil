<?xml version="1.0" encoding="UTF-8"?>
<xsl:stylesheet version="1.0" xmlns:xsl="http://www.w3.org/1999/XSL/Transform" xmlns:w="http://schemas.microsoft.com/wix/2006/wi">
  <xsl:output method="xml" indent="yes" />
  <xsl:template match="@*|node()">
    <xsl:copy><xsl:apply-templates select="@*|node()" /></xsl:copy>
  </xsl:template>
  <xsl:template match="w:File[@Source='$(var.AppSource)\Wayveil.exe']">
    <xsl:copy>
      <xsl:apply-templates select="@*|node()" />
      <w:Shortcut Id="StartMenuShortcut" Name="Wayveil" Directory="ProgramMenuFolder"
                  WorkingDirectory="INSTALLDIR" Advertise="yes" Icon="WayveilIcon.exe" />
    </xsl:copy>
  </xsl:template>
</xsl:stylesheet>
